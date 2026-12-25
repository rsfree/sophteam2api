package welfare

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func newSchedService(t *testing.T, up *fakeUpstream) *Service {
	t.Helper()
	svc, _ := newTestService(t, up)
	return svc
}

// 签到失败绝不能推进 LastDailyDate：否则当天再也不会重试，一次抖动等于漏签一天。
func TestRunDailyFailureDoesNotMarkComplete(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"ret":500,"msg":"boom"}`)
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.Local)
	cfg := DefaultConfig()
	cfg.Base, cfg.HTTP = srv.URL, srv.Client()
	cfg.Logf = func(string, ...any) {}
	cfg.Now = func() time.Time { return now }
	svc := New(cfg, "")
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
	up := &fakeUpstream{}
	svc := newSchedService(t, up)
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.Local)
	svc.cfg.Now = func() time.Time { return now }
	svc.state.DailyFailCount = 3 // 之前失败过，成功后必须清零

	out := svc.RunDaily(context.Background())
	if len(out.Errors) > 0 {
		t.Fatalf("不应有错误: %v", out.Errors)
	}
	svc.mu.Lock()
	lastDaily, fails := svc.state.LastDailyDate, svc.state.DailyFailCount
	svc.mu.Unlock()
	if lastDaily != "2026-12-25" {
		t.Fatalf("LastDailyDate = %q，期望 2026-12-25", lastDaily)
	}
	if fails != 0 {
		t.Fatalf("成功后失败计数应清零，实际 %d", fails)
	}
}

// 退避序列：1,2,4,8,16,32 分钟封顶。
func TestDailyDueBackoff(t *testing.T) {
	up := &fakeUpstream{}
	svc := newSchedService(t, up)
	base := time.Date(2026, 12, 25, 10, 0, 0, 0, time.Local)
	svc.cfg.Now = func() time.Time { return base }
	svc.cfg.CheckInHour = 9
	svc.cfg.AutoCheckIn = true

	// 未到点：不跑
	if svc.dailyDue(time.Date(2026, 12, 25, 8, 59, 0, 0, time.Local)) {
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
	svc.state.LastDailyDate = "2026-12-25"
	if svc.dailyDue(base.Add(2 * time.Hour)) {
		t.Fatal("已成功当天不应再跑")
	}
}

// 没有可领奖励时也要记录检查时间，否则调度每分钟重拉快照，放大上游调用。
func TestClaimAllRecordsCheckEvenWhenEmpty(t *testing.T) {
	up := &fakeUpstream{}
	svc := newSchedService(t, up)
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.Local)
	svc.cfg.Now = func() time.Time { return now }

	if _, err := svc.ClaimAll(context.Background()); err != nil {
		t.Fatalf("ClaimAll: %v", err)
	}
	svc.mu.Lock()
	last := svc.state.LastClaimAt
	svc.mu.Unlock()
	if last.IsZero() {
		t.Fatal("无可领奖励时也应记录检查时间")
	}
}

// 调度 tick：到点（未到 CheckInHour 不跑）→ 一次完成 签到 + 领取 + 提现，并落 LastDailyDate。
func TestSchedulerDailyDoesCheckInClaimWithdraw(t *testing.T) {
	up := &fakeUpstream{}
	svc := newSchedService(t, up)
	// 08:00 < CheckInHour(9)：不触发（上一次领取在 7:59，未到 30 分钟间隔）
	now0 := time.Date(2026, 12, 25, 8, 0, 0, 0, time.Local)
	svc.cfg.Now = func() time.Time { return now0 }
	svc.state.LastClaimAt = now0.Add(-time.Minute)
	svc.tickScheduler(context.Background())
	svc.mu.Lock()
	if svc.state.LastDailyDate != "" || up.snapshotCalls != 0 || up.withdrawCalls != 0 {
		svc.mu.Unlock()
		t.Fatalf("未到签到整点且未到领取间隔不应触发任何上游调用: date=%q snaps=%d withdraw=%d",
			svc.state.LastDailyDate, up.snapshotCalls, up.withdrawCalls)
	}
	svc.mu.Unlock()

	// 09:05：签到(+100k) + 领取充值返利(+7M) + 提现(¥14.2) → 余额 0
	svc.cfg.Now = func() time.Time { return time.Date(2026, 12, 25, 9, 5, 0, 0, time.Local) }
	svc.tickScheduler(context.Background())
	svc.mu.Lock()
	st := svc.state
	svc.mu.Unlock()
	if st.LastDailyDate != "2026-12-25" {
		t.Fatalf("tick 后 LastDailyDate = %q", st.LastDailyDate)
	}
	if st.WithdrawnTokens != 7100000 || st.WithdrawnCny != 14.2 {
		t.Fatalf("tick 应提现 7,100,000 tokens（¥14.2），实际 %d / %.2f", st.WithdrawnTokens, st.WithdrawnCny)
	}
	if up.withdrawCalls != 1 || up.balance != 0 {
		t.Fatalf("提现调用 %d 次、余额 %d，期望 1 次 / 0", up.withdrawCalls, up.balance)
	}

	// 同一天稍后（10:05，距上次 claim 已过 ClaimInterval）：只走 claim 分支，
	// 余额 0 → 不调用提现、不再签到。
	svc.cfg.ClaimInterval = 30 * time.Minute
	svc.cfg.Now = func() time.Time { return time.Date(2026, 12, 25, 10, 10, 0, 0, time.Local) }
	snapsBefore := up.snapshotCalls
	svc.tickScheduler(context.Background())
	if up.withdrawCalls != 1 {
		t.Fatalf("余额 0 的周期检查不应调用提现: calls=%d", up.withdrawCalls)
	}
	if up.snapshotCalls != snapsBefore+2 { // ClaimAll 一次 + 提现前检查一次
		t.Fatalf("周期检查快照调用 = %d，期望 +2（共 %d）", up.snapshotCalls-snapsBefore, up.snapshotCalls)
	}
}

// 调度周期分支：无签到、只到领取间隔 → 领取后自动把新到账的 tokens 提现。
func TestSchedulerClaimThenAutoWithdraw(t *testing.T) {
	// 任务已领过（rewarded），余额 150000 来自既有 token，验证的是「周期领取后自动提现」。
	up := &fakeUpstream{balance: 150000, totalEarned: 150000, rewarded: map[string]bool{"recharge_100": true}}
	svc := newSchedService(t, up)
	svc.cfg.AutoCheckIn = false
	svc.cfg.AutoClaim = true
	svc.cfg.AutoWithdraw = true
	svc.cfg.ClaimInterval = 30 * time.Minute
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.Local)
	svc.cfg.Now = func() time.Time { return now }
	svc.state.LastClaimAt = now.Add(-time.Hour)

	svc.tickScheduler(context.Background())
	svc.mu.Lock()
	st := svc.state
	svc.mu.Unlock()
	if up.withdrawCalls != 1 || up.balance != 0 {
		t.Fatalf("周期领取后应自动提现: calls=%d balance=%d", up.withdrawCalls, up.balance)
	}
	if st.WithdrawnTokens != 150000 || st.WithdrawnCny != 0.3 {
		t.Fatalf("提现记录 = %d / %.2f，期望 150000 / 0.30", st.WithdrawnTokens, st.WithdrawnCny)
	}
}
