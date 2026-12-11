package welfare

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// 签到失败绝不能推进 LastDailyDate：否则当天再也不会重试，一次抖动等于漏签一天。
func TestRunDailyFailureDoesNotMarkComplete(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"ret":500,"msg":"boom"}`)
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.Local)
	cfg := DefaultConfig()
	cfg.Base, cfg.HTTP = srv.URL, srv.Client()
	cfg.Logf = func(string, ...any) {}
	cfg.Now = func() time.Time { return now }
	svc := New(cfg, nil, "")
	svc.Client().SetTokens("a", "r", time.Time{})

	out := svc.RunDaily(context.Background())
	if len(out.Errors) == 0 {
		t.Fatal("失败场景应返回错误")
	}
	svc.mu.Lock()
	lastDaily, fails := svc.state.LastDailyDate, svc.state.DailyFailCount
	svc.mu.Unlock()
	if lastDaily != "" {
		t.Fatalf("失败后 LastDailyDate 应为空，实际 %q（会导致当天不再重试）", lastDaily)
	}
	if fails != 1 {
		t.Fatalf("失败计数 = %d，期望 1", fails)
	}
}

// 成功走 fakeUpstream 的正路，应推进日期并清零失败计数。
func TestRunDailySuccessMarksComplete(t *testing.T) {
	up := &fakeUpstream{dailyLimit: 7200}
	svc, _ := newTestService(t, up, nil)
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.Local)
	svc.cfg.Now = func() time.Time { return now }
	svc.state.DailyFailCount = 3 // 之前失败过，成功后必须清零

	out := svc.RunDaily(context.Background())
	if len(out.Errors) > 0 {
		t.Fatalf("不应有错误: %v", out.Errors)
	}
	svc.mu.Lock()
	lastDaily, fails := svc.state.LastDailyDate, svc.state.DailyFailCount
	svc.mu.Unlock()
	if lastDaily != "2026-12-12" {
		t.Fatalf("LastDailyDate = %q，期望 2026-12-12", lastDaily)
	}
	if fails != 0 {
		t.Fatalf("成功后失败计数应清零，实际 %d", fails)
	}
}

// 退避序列：1,2,4,8,16,32 分钟封顶。
func TestDailyDueBackoff(t *testing.T) {
	up := &fakeUpstream{dailyLimit: 7200}
	svc, _ := newTestService(t, up, nil)
	base := time.Date(2026, 12, 12, 10, 0, 0, 0, time.Local)
	svc.cfg.Now = func() time.Time { return base }
	svc.cfg.CheckInHour = 9
	svc.cfg.AutoCheckIn = true

	// 未到点：不跑
	if svc.dailyDue(time.Date(2026, 12, 12, 8, 59, 0, 0, time.Local)) {
		t.Fatal("未到签到整点不应触发")
	}
	// 到点且无失败记录：跑
	if !svc.dailyDue(base) {
		t.Fatal("到点应触发")
	}

	// 失败 1 次：30 秒内不重试，90 秒后重试
	svc.state.DailyFailCount = 1
	svc.state.LastDailyAttempt = base
	if svc.dailyDue(base.Add(30 * time.Second)) {
		t.Fatal("失败后 30 秒内不应重试")
	}
	if !svc.dailyDue(base.Add(90 * time.Second)) {
		t.Fatal("失败 1 分钟后应重试")
	}

	// 失败 7 次：封顶 32 分钟
	svc.state.DailyFailCount = 7
	svc.state.LastDailyAttempt = base
	if svc.dailyDue(base.Add(31 * time.Minute)) {
		t.Fatal("封顶后 31 分钟不应重试")
	}
	if !svc.dailyDue(base.Add(33 * time.Minute)) {
		t.Fatal("封顶 32 分钟后应重试")
	}

	// 今天已成功：任何情况下都不跑
	svc.state.LastDailyDate = "2026-12-12"
	if svc.dailyDue(base.Add(2 * time.Hour)) {
		t.Fatal("已成功当天不应再跑")
	}
}

// 没有可领奖励时也要记录检查时间，否则调度每分钟重拉快照，放大上游调用。
func TestClaimAllRecordsCheckEvenWhenEmpty(t *testing.T) {
	up := &fakeUpstream{dailyLimit: 7200}
	svc, _ := newTestService(t, up, nil)
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.Local)
	svc.cfg.Now = func() time.Time { return now }

	claims, err := svc.ClaimAll(context.Background())
	if err != nil {
		t.Fatalf("ClaimAll: %v", err)
	}
	_ = claims // fakeUpstream 默认无完成项
	svc.mu.Lock()
	last := svc.state.LastClaimAt
	svc.mu.Unlock()
	if last.IsZero() {
		t.Fatal("无可领奖励时也应记录检查时间")
	}
}
