package codepool

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

type fakeProv struct {
	logged bool
	tok    string
	err    error
	calls  int
}

func (f *fakeProv) LoggedIn() bool { return f.logged }
func (f *fakeProv) SAT(ctx context.Context) (string, error) {
	t, _, e := f.SATExpiring(ctx)
	return t, e
}
func (f *fakeProv) SATExpiring(ctx context.Context) (string, int64, error) {
	f.calls++
	if f.err != nil {
		return "", 0, f.err
	}
	return f.tok, 1700000000000, nil
}
func (f *fakeProv) Status() map[string]any { return map[string]any{"logged_in": f.logged} }

func TestFailoverAndCooldown(t *testing.T) {
	p1 := &fakeProv{logged: true, err: errors.New("quota_exhausted（quota_exhausted, http 402）")}
	p2 := &fakeProv{logged: true, tok: "sat-ok-p2"}
	pool := New("", satZeroTpl(), p1, "主账号")
	if _, err := pool.Add("备用", p2); err != nil {
		t.Fatal(err)
	}
	if !pool.LoggedIn() {
		t.Fatal("应视为有登录账号")
	}
	tok, _, err := pool.SATExpiring(context.Background())
	if err != nil || tok != "sat-ok-p2" {
		t.Fatalf("应换到 p2: tok=%q err=%v", tok, err)
	}
	if p1.calls != 1 || p2.calls != 1 {
		t.Fatalf("调用次数 p1=%d p2=%d", p1.calls, p2.calls)
	}
	// p1 进入冷却 → 下一次直接走 p2，不再碰 p1
	tok, _, err = pool.SATExpiring(context.Background())
	if err != nil || tok != "sat-ok-p2" || p1.calls != 1 {
		t.Fatalf("p1 应被冷却跳过: tok=%q p1.calls=%d err=%v", tok, p1.calls, err)
	}
	// 禁用 p2、清掉 p1 冷却 → 只剩 p1 且失败 → 报错含最后一次错误
	views := pool.List()
	if len(views) != 2 || views[0].Requests != 0 || views[1].Requests != 2 || !views[0].Cooling {
		t.Fatalf("视图不对: %+v", views)
	}
	for _, v := range views {
		if v.ID == p2id(pool) {
			pool.SetEnabled(v.ID, false)
		}
	}
	pool.ResetCooldown("primary")
	_, _, err = pool.SATExpiring(context.Background())
	if err == nil || !strings.Contains(err.Error(), "quota_exhausted") {
		t.Fatalf("应报最后一次错误: %v", err)
	}
}

func p2id(p *Pool) string {
	for _, v := range p.List() {
		if !v.Primary {
			return v.ID
		}
	}
	return ""
}

func TestRemoveAndDisablePrimary(t *testing.T) {
	p1 := &fakeProv{logged: true, tok: "p1"}
	pool := New("", satZeroTpl(), p1, "")
	p2 := &fakeProv{logged: false}
	_, _ = pool.Add("x", p2)
	if pool.Remove("primary") {
		t.Fatal("主账号不应可删")
	}
	if !pool.SetEnabled("primary", false) || pool.LoggedIn() {
		t.Fatal("禁用主账号后应无可用登录")
	}
	if id := p2id(pool); id == "" || !pool.Remove(id) || p2id(pool) != "" {
		t.Fatal("备用账号应可删除")
	}
	if pool.Stats()["total"] != 1 {
		t.Fatalf("stats 不对: %v", pool.Stats())
	}
}

func TestEventsRecorded(t *testing.T) {
	p1 := &fakeProv{logged: true, err: errors.New("quota_exhausted, http 402")}
	p2 := &fakeProv{logged: true, tok: "ok"}
	pool := New("", satZeroTpl(), p1, "主账号")
	_, _ = pool.Add("备用", p2)
	if _, _, err := pool.SATExpiring(context.Background()); err != nil {
		t.Fatal(err)
	}
	evs := pool.Events(0)
	var kinds []string
	for _, e := range evs {
		kinds = append(kinds, e.Kind)
	}
	joined := strings.Join(kinds, ",")
	for _, want := range []string{"add", "pick", "fail", "ok"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("事件缺 %s: %s", want, joined)
		}
	}
	if evs[0].At.IsZero() || evs[0].Message == "" {
		t.Fatalf("事件字段不完整: %+v", evs[0])
	}
}

type refreshProv struct {
	fakeProv
	expiresIn  time.Duration
	refreshed  int
	refreshErr error
}

func (r *refreshProv) Status() map[string]any {
	exp := time.Now().Add(r.expiresIn).UTC().Format(time.RFC3339)
	return map[string]any{"logged_in": r.logged, "access_token_expires_at": exp, "access_token_expired": r.expiresIn <= 0}
}
func (r *refreshProv) Refresh(ctx context.Context) error {
	r.refreshed++
	if r.refreshErr != nil {
		return r.refreshErr
	}
	r.expiresIn = time.Hour
	return nil
}

func TestKeepAliveRefreshesOnlyWhenNearExpiry(t *testing.T) {
	soon := &refreshProv{fakeProv: fakeProv{logged: true, tok: "a"}, expiresIn: 5 * time.Minute}
	fresh := &refreshProv{fakeProv: fakeProv{logged: true, tok: "b"}, expiresIn: 50 * time.Minute}
	bad := &refreshProv{fakeProv: fakeProv{logged: true, tok: "c"}, expiresIn: -time.Minute, refreshErr: errors.New("refresh_token 已吊销")}
	pool := New("", satZeroTpl(), soon, "主账号")
	if _, err := pool.Add("fresh", fresh); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Add("bad", bad); err != nil {
		t.Fatal(err)
	}
	ref, skip, fail := pool.KeepAliveOnce(context.Background(), 15*time.Minute)
	if ref != 1 || skip != 1 || fail != 1 {
		t.Fatalf("refreshed=%d skipped=%d failed=%d, 期望 1/1/1", ref, skip, fail)
	}
	if soon.refreshed != 1 || fresh.refreshed != 0 || bad.refreshed != 1 {
		t.Fatalf("调用次数 soon=%d fresh=%d bad=%d", soon.refreshed, fresh.refreshed, bad.refreshed)
	}
	evs := pool.Events(0)
	foundOK, foundErr := false, false
	for _, e := range evs {
		if e.Kind == "keepalive" && e.Level == "info" {
			foundOK = true
		}
		if e.Kind == "keepalive" && e.Level == "error" {
			foundErr = true
		}
	}
	if !foundOK || !foundErr {
		t.Fatalf("保活事件缺失: ok=%v err=%v", foundOK, foundErr)
	}
}
