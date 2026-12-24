package codepool

import (
	"context"
	"errors"
	"testing"
	"time"
)

var err402 = errors.New("quota_exhausted（quota_exhausted, http 402）")

// expireCooldown 把账号的冷却提前清掉（模拟冷却自然到期），连败计数保留。
func expireCooldown(pool *Pool, id string) {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	for _, a := range pool.accounts {
		if a.ID == id {
			a.CooldownUntil = time.Time{}
		}
	}
}

func streakOf(pool *Pool, id string) int {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	for _, a := range pool.accounts {
		if a.ID == id {
			return a.FailStreak
		}
	}
	return -1
}

func cooldownRemaining(pool *Pool, id string) time.Duration {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	for _, a := range pool.accounts {
		if a.ID == id {
			return time.Until(a.CooldownUntil)
		}
	}
	return -1
}

// 冷却按连败次数指数退避：402 为 6h → 12h → 24h 封顶（±10% 抖动），成功一次清零。
func TestExponentialBackoffByStreak(t *testing.T) {
	prov := &fakeProv{logged: true, err: err402}
	pool := New("", satZeroTpl(), prov, "p1")
	ctx := context.Background()
	bounds := []struct{ min, max time.Duration }{
		{5*time.Hour + 24*time.Minute, 6*time.Hour + 36*time.Minute},   // 6h ±10%
		{10*time.Hour + 48*time.Minute, 13*time.Hour + 12*time.Minute}, // 12h ±10%
		{21*time.Hour + 36*time.Minute, 26*time.Hour + 24*time.Minute}, // 24h ±10%
		{21*time.Hour + 36*time.Minute, 26*time.Hour + 24*time.Minute}, // 封顶 24h ±10%
	}
	for i, b := range bounds {
		_, _, err := pool.SATExpiring(ctx)
		if err == nil {
			t.Fatalf("第 %d 次应失败", i+1)
		}
		if got := streakOf(pool, "primary"); got != i+1 {
			t.Fatalf("第 %d 次失败后 FailStreak=%d，期望 %d", i+1, got, i+1)
		}
		if d := cooldownRemaining(pool, "primary"); d < b.min || d > b.max {
			t.Fatalf("连败 %d 次冷却=%v，期望在 [%v,%v]", i+1, d, b.min, b.max)
		}
		expireCooldown(pool, "primary")
	}
	// 成功一次即清零连败。
	prov.err = nil
	if _, _, err := pool.SATExpiring(ctx); err != nil {
		t.Fatalf("成功分支失败: %v", err)
	}
	if got := streakOf(pool, "primary"); got != 0 {
		t.Fatalf("成功后 FailStreak 应清零，得到 %d", got)
	}
}

// 401 与其它错误同样指数退避，且各有上限。
func TestBackoffClasses(t *testing.T) {
	pool := New("", satZeroTpl(), &fakeProv{logged: true}, "p1")
	cases := []struct {
		err      error
		streak   int
		min, max time.Duration
	}{
		{errors.New("401 unauthorized"), 1, 54 * time.Second, 66 * time.Second},
		{errors.New("401 unauthorized"), 2, 108 * time.Second, 132 * time.Second},
		{errors.New("401 unauthorized"), 20, 13*time.Minute + 30*time.Second, 16*time.Minute + 30*time.Second}, // 封顶 15m ±10%
		{errors.New("boom"), 1, 27 * time.Second, 33 * time.Second},
		{errors.New("boom"), 2, 54 * time.Second, 66 * time.Second},
		{errors.New("boom"), 20, 9 * time.Minute, 11 * time.Minute}, // 封顶 10m ±10%
	}
	for _, c := range cases {
		d, _ := pool.satBackoff(c.err, c.streak)
		if d < c.min || d > c.max {
			t.Errorf("satBackoff(%q, %d) = %v，期望 [%v,%v]", c.err, c.streak, d, c.min, c.max)
		}
	}
	// SetCooldownMax 改 402 退避上限。
	pool.SetCooldownMax(time.Hour)
	if d, _ := pool.satBackoff(err402, 5); d > 66*time.Minute || d < 54*time.Minute {
		t.Errorf("封顶 1h 后退避 = %v，期望 ≈1h", d)
	}
}

// 死号（连败>0，冷却到期后）排序在干净号之后：
// fill 模式下不会一到期就抢回窗口；只有干净号耗尽后才会轮到它探活。
func TestDeadAccountRankedAfterClean(t *testing.T) {
	dead := &fakeProv{logged: true, err: err402}
	clean := &fakeProv{logged: true, tok: "sat-clean"}
	pool := New("", satZeroTpl(), dead, "dead")
	if _, err := pool.Add("clean", clean); err != nil {
		t.Fatal(err)
	}
	// 第一次：窗口只有 dead（干净号才是候选？——两者都干净时按池序 dead 在前）
	if _, _, err := pool.SATExpiring(context.Background()); err != nil {
		// dead 失败 → 循环自动换到 clean，应该成功
		t.Fatalf("应自动换到 clean: %v", err)
	}
	if dead.calls != 1 || clean.calls != 1 {
		t.Fatalf("calls dead=%d clean=%d，期望 1/1", dead.calls, clean.calls)
	}
	// dead 冷却到期（连败 1），clean 是干净号 → 新请求仍选 clean，不探 dead。
	expireCooldown(pool, "primary")
	for i := 0; i < 3; i++ {
		tok, _, err := pool.SATExpiring(context.Background())
		if err != nil || tok != "sat-clean" {
			t.Fatalf("dead 冷却到期后仍应先用 clean: tok=%q err=%v", tok, err)
		}
	}
	if dead.calls != 1 {
		t.Fatalf("干净号可用时不应探活死号: dead.calls=%d", dead.calls)
	}
	// clean 也耗尽（402，连败 1）→ 两个都是连败号，按连败次数/池序 dead(1) 先探活一次 → 又 402（连败 2，退避 12h）→ clean 探活。
	clean.err = err402
	if _, _, err := pool.SATExpiring(context.Background()); err == nil {
		t.Fatal("两个号都 402 时应返回错误")
	}
	// clean: 1(首次) + 3(干净复用) + 1(本次失败) = 5；dead: 1(首次) + 1(探活) = 2。
	if dead.calls != 2 || clean.calls != 5 {
		t.Fatalf("calls dead=%d clean=%d，期望 2/5", dead.calls, clean.calls)
	}
	if streakOf(pool, "primary") != 2 {
		t.Fatalf("dead 第二次 402 后连败应为 2，得到 %d", streakOf(pool, "primary"))
	}
}

// 并发重复失败不重复累加连败：账号已在冷却中时再来一次失败只记事件，不抬退避指数。
func TestDuplicateFailureDoesNotEscalateStreak(t *testing.T) {
	pool := New("", satZeroTpl(), &fakeProv{logged: true}, "p1")
	pool.mu.Lock()
	acc := pool.accounts[0]
	pool.mu.Unlock()
	pool.markResult(acc, err402)
	if acc.FailStreak != 1 {
		t.Fatalf("首次失败 streak=%d", acc.FailStreak)
	}
	cd := acc.CooldownUntil
	pool.markResult(acc, err402)
	if acc.FailStreak != 1 || !acc.CooldownUntil.Equal(cd) {
		t.Fatalf("冷却中重复失败不应升级: streak=%d cooldown=%v (原 %v)", acc.FailStreak, acc.CooldownUntil, cd)
	}
	if acc.Errors != 2 {
		t.Fatalf("Errors 仍应计数: %d", acc.Errors)
	}
}

// 手动清冷却（单账号 / 全部）同时把连败计数归零：充值后点「清冷却」立即可用。
func TestResetClearsFailStreak(t *testing.T) {
	dead := &fakeProv{logged: true, err: err402}
	pool := New("", satZeroTpl(), &fakeProv{logged: true, tok: "sat-p1"}, "p1")
	if _, err := pool.Add("dead", dead); err != nil {
		t.Fatal(err)
	}
	// 让 p1 先用着；手工触发 dead 一次失败：直接用 markResult 推进 streak。
	pool.mu.Lock()
	var acc *Account
	for _, a := range pool.accounts {
		if a.Label == "dead" {
			acc = a
		}
	}
	pool.mu.Unlock()
	pool.markResult(acc, err402)
	pool.markResult(acc, errors.New("boom")) // 冷却中 → 不升级
	if acc.FailStreak != 1 {
		t.Fatalf("streak=%d", acc.FailStreak)
	}
	// 全部清零 → streak 归零、冷却清空。
	pool.ResetAllCooldowns()
	if acc.FailStreak != 0 || !acc.CooldownUntil.IsZero() {
		t.Fatalf("ResetAllCooldowns 后 streak=%d cooldown=%v", acc.FailStreak, acc.CooldownUntil)
	}
	// 单账号清理同样归零。
	pool.markResult(acc, err402)
	pool.ResetCooldown(acc.ID)
	if acc.FailStreak != 0 || !acc.CooldownUntil.IsZero() {
		t.Fatalf("ResetCooldown 后 streak=%d cooldown=%v", acc.FailStreak, acc.CooldownUntil)
	}
}

// 连败次数与最近成功时间落盘：重启后恢复（排序不因重启把死号放回前面）。
func TestFailStreakAndLastOKPersisted(t *testing.T) {
	dir := t.TempDir()
	pool := New(dir, satZeroTpl(), &fakeProv{logged: true}, "primary")
	good := &fakeProv{logged: true, tok: "sat-good"}
	if _, err := pool.Add("good", good); err != nil {
		t.Fatal(err)
	}
	if _, _, err := pool.SATExpiring(context.Background()); err != nil { // primary 成功
		t.Fatal(err)
	}
	pool.mu.Lock()
	var acc *Account
	for _, a := range pool.accounts {
		if a.Label == "good" {
			acc = a
		}
	}
	pool.mu.Unlock()
	pool.markResult(acc, err402)
	expireCooldown(pool, acc.ID)
	pool.markResult(acc, err402) // 连败 2
	if acc.FailStreak != 2 {
		t.Fatalf("streak=%d", acc.FailStreak)
	}

	pool2 := New(dir, satZeroTpl(), &fakeProv{logged: false}, "primary")
	if err := pool2.Load(); err != nil {
		t.Fatal(err)
	}
	var got *View
	for _, v := range pool2.List() {
		if v.Label == "good" {
			vv := v
			got = &vv
		}
	}
	if got == nil || got.FailStreak != 2 || !got.Cooling {
		t.Fatalf("重启后连败/冷却未恢复: %+v", got)
	}
	// primary 的 LastUsedAt 没持久化（主账号不入索引）——good 没成功过。
	// 再造一个成功过的账号验证 last_ok_at 恢复。
	okProv := &fakeProv{logged: true, tok: "sat-ok2"}
	v, err := pool2.Add("ok2", okProv)
	if err != nil {
		t.Fatal(err)
	}
	// 让 ok2 成为唯一可用号并成功一次
	pool2.SetSchedule(ScheduleRoundRobin, 10)
	if _, _, err := pool2.SATExpiring(context.Background()); err != nil {
		t.Fatalf("ok2 应成功: %v", err)
	}
	pool3 := New(dir, satZeroTpl(), &fakeProv{logged: false}, "primary")
	if err := pool3.Load(); err != nil {
		t.Fatal(err)
	}
	for _, x := range pool3.List() {
		if x.ID == v.ID && x.LastUsedAt == "" {
			t.Fatalf("重启后 ok2 的最近使用时间丢了: %+v", x)
		}
	}
}

// 主账号（data/sat.json，不入索引的账号条目）的冷却/连败/最近成功也随索引持久化：
// 重启后不会被当成干净号立刻再探一次 402。
func TestPrimaryCooldownPersistedAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	pool := New(dir, satZeroTpl(), &fakeProv{logged: true, err: err402}, "primary")
	ctx := context.Background()
	if _, _, err := pool.SATExpiring(ctx); err == nil {
		t.Fatal("应失败")
	}
	expireCooldown(pool, "primary")
	if _, _, err := pool.SATExpiring(ctx); err == nil {
		t.Fatal("应第二次失败")
	}
	// 连败 2 → 退避 12h ±10%。
	pool2 := New(dir, satZeroTpl(), &fakeProv{logged: true, tok: "sat-new"}, "primary")
	if err := pool2.Load(); err != nil {
		t.Fatal(err)
	}
	v := primaryView(pool2)
	if v == nil || !v.Cooling || v.FailStreak != 2 {
		t.Fatalf("重启后主账号冷却/连败应恢复: %+v", v)
	}
	if d := cooldownRemaining(pool2, "primary"); d < 10*time.Hour || d > 14*time.Hour {
		t.Fatalf("重启后主账号剩余冷却 = %v，期望 ≈12h", d)
	}
	// 主账号冷却中 → 不会选它（窗口为空 → 报无可用账号）。
	if _, _, err := pool2.SATExpiring(ctx); err == nil {
		t.Fatal("主账号冷却中不应被选中")
	}
}
