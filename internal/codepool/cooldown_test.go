package codepool

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// 402 quota_exhausted 是「预付余额为 0」的持久状态：冷却用长冷却（默认 6h），
// 并且冷却状态落盘——重启/发版后不会重新把整池死号挨个试一遍。
func TestQuotaExhaustedLongCooldownPersisted(t *testing.T) {
	dir := t.TempDir()
	p1 := &fakeProv{logged: true, err: errors.New("quota_exhausted（quota_exhausted, http 402）")}
	p2 := &fakeProv{logged: true, tok: "sat-ok"}
	pool := New(dir, satZeroTpl(), p1, "primary")
	if _, err := pool.Add("good", p2); err != nil {
		t.Fatal(err)
	}
	pool.SetCooldownExhausted(6 * time.Hour)

	tok, _, err := pool.SATExpiring(context.Background())
	if err != nil || tok != "sat-ok" {
		t.Fatalf("应换到可用账号: tok=%q err=%v", tok, err)
	}
	views := pool.List()
	if len(views) != 2 {
		t.Fatalf("views = %+v", views)
	}
	// 视图里应明确是 402 长冷却：冷却截止时间约 6 小时后（而非旧的 10 分钟）。
	var cooled *View
	for i := range views {
		if views[i].Primary {
			cooled = &views[i]
		}
	}
	if cooled == nil || !cooled.Cooling || cooled.LastError == "" {
		t.Fatalf("primary 应处于冷却: %+v", cooled)
	}
	until, err := time.Parse(time.RFC3339, cooled.CooldownUntil)
	if err != nil {
		t.Fatalf("cooldown_until 解析失败: %q", cooled.CooldownUntil)
	}
	if d := time.Until(until); d < 5*time.Hour || d > 7*time.Hour {
		t.Fatalf("402 冷却应约 6 小时，实际剩余 %v", d)
	}

	// 重新构造同目录的池并 Load：非主账号的 402 冷却必须能从索引读回来。
	p2dir := t.TempDir()
	deadPrimary := &fakeProv{logged: true, err: errors.New("quota_exhausted, http 402")}
	dead := &fakeProv{logged: true, err: errors.New("quota_exhausted, http 402")}
	alive := &fakeProv{logged: true, tok: "sat-alive"}
	pool2 := New(p2dir, satZeroTpl(), deadPrimary, "primary")
	if _, err := pool2.Add("dead", dead); err != nil {
		t.Fatal(err)
	}
	if _, err := pool2.Add("alive", alive); err != nil {
		t.Fatal(err)
	}
	pool2.SetCooldownExhausted(6 * time.Hour)
	if tok, _, err := pool2.SATExpiring(context.Background()); err != nil || tok != "sat-alive" {
		t.Fatalf("应换到 alive: tok=%q err=%v", tok, err)
	}
	// 重启：新 Pool 从索引读回冷却（primary 不持久化，这里换成可用账号模拟正常重启）。
	pool2b := New(p2dir, satZeroTpl(), &fakeProv{logged: true, tok: "sat-p"}, "primary")
	if err := pool2b.Load(); err != nil {
		t.Fatal(err)
	}
	var deadView *View
	for _, v := range pool2b.List() {
		if v.Label == "dead" {
			vv := v
			deadView = &vv
		}
	}
	if deadView == nil || !deadView.Cooling || !strings.Contains(deadView.LastError, "quota_exhausted") {
		t.Fatalf("重启后 402 冷却应保留: %+v", deadView)
	}
	// 主账号的冷却/连败也随索引持久化（重启后不会被当干净号立刻再探一次 402）；
	// 清掉主账号冷却后，pool2b 里只有主账号可用（alive 的假凭证无 state 文件），
	// 此时验证「冷却中的死号不再被选中」。
	if v := primaryView(pool2b); v == nil || !v.Cooling {
		t.Fatalf("重启后主账号冷却应保留: %+v", v)
	}
	pool2b.ResetCooldown("primary")
	if _, _, err := pool2b.SATExpiring(context.Background()); err != nil {
		t.Fatal(err)
	}
	if dead.calls != 1 {
		t.Fatalf("重启后仍应跳过冷却中的账号，dead calls=%d", dead.calls)
	}
}

// ResetAllCooldowns 清空全部冷却并返回清除数量（充值/赠金到账后批量解除 402 冷却用）。
func TestResetAllCooldowns(t *testing.T) {
	p1 := &fakeProv{logged: true, err: errors.New("quota_exhausted, http 402")}
	p2 := &fakeProv{logged: true, err: errors.New("quota_exhausted, http 402")}
	p3 := &fakeProv{logged: true, tok: "sat-3"}
	pool := New(t.TempDir(), satZeroTpl(), p1, "primary")
	if _, err := pool.Add("p2", p2); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Add("p3", p3); err != nil {
		t.Fatal(err)
	}
	if _, _, err := pool.SATExpiring(context.Background()); err != nil {
		t.Fatal(err)
	}
	// 两个死号都冷却，只清掉一个（单账号 reset）不影响另一个。
	if !pool.ResetCooldown("primary") {
		t.Fatal("ResetCooldown(primary) 失败")
	}
	views := pool.List()
	cooling := 0
	for _, v := range views {
		if v.Cooling {
			cooling++
		}
	}
	if cooling != 1 {
		t.Fatalf("单账号清理后仍应剩 1 个冷却，实际 %d", cooling)
	}
	// 全部清理：返回被清除的账号数（含 p3 的 LastError 为空、未冷却 → 不计）。
	n := pool.ResetAllCooldowns()
	if n != 1 {
		t.Fatalf("ResetAllCooldowns = %d，期望 1", n)
	}
	for _, v := range pool.List() {
		if v.Cooling || v.LastError != "" {
			t.Fatalf("清理后仍有冷却/错误: %+v", v)
		}
	}
}

// 请求上下文已取消 / 超时不算账号故障：不冷却、不计错误，也不继续把剩余账号
// 批量打成默认冷却（避免一次客户端超时把还没试到的账号全 penalty 掉）。
type ctxCancelProv struct {
	calls int
}

func (c *ctxCancelProv) LoggedIn() bool { return true }
func (c *ctxCancelProv) Status() map[string]any {
	return map[string]any{"logged_in": true}
}
func (c *ctxCancelProv) SAT(ctx context.Context) (string, error) {
	_, _, err := c.SATExpiring(ctx)
	return "", err
}
func (c *ctxCancelProv) SATExpiring(ctx context.Context) (string, int64, error) {
	c.calls++
	<-ctx.Done()
	return "", 0, ctx.Err()
}

func TestSATExpiringContextExpiredDoesNotCoolAccounts(t *testing.T) {
	c1 := &ctxCancelProv{}
	c2 := &ctxCancelProv{}
	pool := New("", satZeroTpl(), c1, "primary")
	if _, err := pool.Add("p2", c2); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, _, err := pool.SATExpiring(ctx); err == nil {
		t.Fatal("ctx 超时应返回错误")
	}
	if c1.calls != 1 || c2.calls != 0 {
		t.Fatalf("ctx 到期后不应继续试探剩余账号: c1=%d c2=%d", c1.calls, c2.calls)
	}
	for _, v := range pool.List() {
		if v.Cooling || v.Errors != 0 {
			t.Fatalf("ctx 到期不应冷却/记错: %+v", v)
		}
	}
}

func primaryView(p *Pool) *View {
	for _, v := range p.List() {
		if v.Primary {
			vv := v
			return &vv
		}
	}
	return nil
}
