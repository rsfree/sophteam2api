package codepool

import (
	"testing"
	"time"
)

// Web 会话（用于自动刷新额度快照）只对「调度窗口内 + 有 refreshToken + 未失效」的账号生效；
// 距上次成功刷新不足 minAge 的跳过；restart 后从索引恢复。
func TestWebSessionTargetsAndPersistence(t *testing.T) {
	dir := t.TempDir()
	provs := map[string]*fakeProv{
		"p1": {logged: true, tok: "sat-p1"},
		"p2": {logged: true, tok: "sat-p2"},
		"p3": {logged: true, tok: "sat-p3"},
	}
	pool := New(dir, satZeroTpl(), provs["p1"], "p1")
	v2, err := pool.Add("p2", provs["p2"])
	if err != nil {
		t.Fatal(err)
	}
	v3, err := pool.Add("p3", provs["p3"])
	if err != nil {
		t.Fatal(err)
	}
	if err := pool.SetSchedule(ScheduleFill, 2); err != nil { // 窗口 = p1、p2
		t.Fatal(err)
	}
	now := time.Now()
	stale := now.Add(-2 * time.Hour).Format(time.RFC3339)
	fresh := now.Add(-5 * time.Minute).Format(time.RFC3339)

	// p1：refreshToken + 2 小时前刷新过（到点）；p2：refreshToken + 刚刷新过（跳过）；
	// p3：窗口外，即使到点也不刷。
	pool.SetWebSession("primary", WebSession{AccessToken: "at-1", RefreshToken: "rt-1", UpdatedAt: stale})
	pool.SetWebSession(v2.ID, WebSession{AccessToken: "at-2", RefreshToken: "rt-2", UpdatedAt: fresh})
	pool.SetWebSession(v3.ID, WebSession{AccessToken: "at-3", RefreshToken: "rt-3", UpdatedAt: stale})

	targets := pool.WebRefreshTargets(15*time.Minute, now)
	if len(targets) != 1 || targets[0].ID != "primary" || targets[0].Label != "p1" {
		t.Fatalf("targets = %+v，期望只含 primary（p2 未到间隔、p3 窗口外）", targets)
	}
	// minAge=0：窗口内两个有 refreshToken 的号都刷（p2 也到点）。
	if got := pool.WebRefreshTargets(0, now); len(got) != 2 {
		t.Fatalf("minAge=0 应返回窗口内 2 个号，得到 %+v", got)
	}

	// 视图字段：p1.WebRefresh=true WebAt=stale；p2 同理；p3（窗口外但有会话）也 WebRefresh=true。
	views := pool.List()
	byLabel := map[string]View{}
	for _, v := range views {
		byLabel[v.Label] = v
	}
	if v := byLabel["p1"]; !v.WebRefresh || v.WebAt != stale || v.WebError != "" {
		t.Fatalf("p1 视图 Web 字段不对: %+v", v)
	}

	// refreshToken 失效（401/403）：标 disabled → 不再作为目标，视图 WebRefresh=false 带错误。
	pool.SetWebSessionError("primary", "invalid refresh token", true)
	if got := pool.WebRefreshTargets(0, now); len(got) != 1 || got[0].ID != v2.ID {
		t.Fatalf("disabled 后 targets = %+v，期望只剩 p2", got)
	}
	views = pool.List()
	for _, v := range views {
		if v.ID == "primary" {
			if v.WebRefresh || v.WebError == "" {
				t.Fatalf("disabled 的账号应 WebRefresh=false 且带 WebError: %+v", v)
			}
		}
	}

	// 重新粘贴会话（saveWebAuth 的语义）：清 error/disabled，UpdatedAt 更新。
	pool.SetWebSession("primary", WebSession{AccessToken: "at-1", RefreshToken: "rt-1b", UpdatedAt: fresh})

	// 重启后从索引恢复 Web 会话。
	p2 := New(dir, satZeroTpl(), &fakeProv{logged: true, tok: "sat-p1"}, "p1")
	if err := p2.Load(); err != nil {
		t.Fatal(err)
	}
	ws, ok := p2.WebSession("primary")
	if !ok || ws.RefreshToken != "rt-1b" || ws.AccessToken != "at-1" || ws.UpdatedAt != fresh {
		t.Fatalf("重启后 primary Web 会话 = %+v ok=%v，期望 rt-1b/at-1/%s", ws, ok, fresh)
	}
	ws2, ok := p2.WebSession(v2.ID)
	if !ok || ws2.RefreshToken != "rt-2" {
		t.Fatalf("重启后 p2 Web 会话 = %+v ok=%v", ws2, ok)
	}
	// 重启后视图也能看到 refresh 标记。
	for _, v := range p2.List() {
		if v.Label == "p2" && (!v.WebRefresh || v.WebAt != fresh) {
			t.Fatalf("重启后 p2 视图 Web 字段不对: %+v", v)
		}
	}
}
