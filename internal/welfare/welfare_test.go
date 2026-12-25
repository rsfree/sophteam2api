package welfare

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// fakeUpstream 模拟 /api/sys/* 业务语义（签到 / 领奖 / 提现 / 会话刷新）。
type fakeUpstream struct {
	mu sync.Mutex

	checkedIn      bool
	balance        int64
	totalEarned    int64
	totalWithdrawn int64
	claimCalls     []string
	refreshCalls   int
	snapshotCalls  int
	withdrawCalls  int
	withdrawRaw    string // 最近一次提现请求体（校验为 {}）
	withdrawFail   bool
	checkinFail    bool
	// rewarded 已领取的任务（taskKey -> true）；快照据此回传 rewarded 状态。
	rewarded map[string]bool
}

func (f *fakeUpstream) handler() http.Handler {
	mux := http.NewServeMux()

	writeOK := func(w http.ResponseWriter, result any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": 0, "message": "请求成功", "result": result,
		})
	}
	writeBizErr := func(w http.ResponseWriter, code int, status int, msg string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": status, "message": msg, "result": nil,
			"error":      map[string]any{"code": "BUSINESS_FAIL", "message": msg},
			"request_id": "test-req",
		})
	}

	mux.HandleFunc("POST /api/sys/login/refresh", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.refreshCalls++
		f.mu.Unlock()
		if body["refreshToken"] != "refresh-good" {
			writeBizErr(w, 401, 10023, "refresh token is not valid")
			return
		}
		writeOK(w, map[string]any{
			"token": "fresh-token", "refreshToken": "refresh-good",
			"expires": time.Now().Add(time.Hour).Format(time.RFC3339),
		})
	})

	mux.HandleFunc("GET /api/sys/checkin/welfare", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer access-good" &&
			r.Header.Get("Authorization") != "Bearer fresh-token" {
			writeBizErr(w, 401, 10023, "token invalid")
			return
		}
		f.mu.Lock()
		f.snapshotCalls++
		checked := f.checkedIn
		bal, earned, withdrawn := f.balance, f.totalEarned, f.totalWithdrawn
		refundDone := f.rewarded["recharge_100"]
		f.mu.Unlock()
		writeOK(w, map[string]any{
			"checkIn": map[string]any{
				"tokenBalance": bal, "totalEarned": earned, "totalWithdrawn": withdrawn,
				"todayCheckedIn": checked, "currentContinuousDays": 1, "totalCheckInDays": 1,
				"lastCheckInDate": nil,
				"todayPotentialReward": map[string]any{
					"dailyReward": 100000, "milestoneReward": 0, "totalReward": 100000,
				},
				"nextMilestone": map[string]any{"days": 3, "reward": 100000, "remainingDays": 2},
				"monthlyCalendar": []map[string]any{
					{"date": "2026-12-11", "checkedIn": checked, "reward": nil},
				},
			},
			"dailyTasks": map[string]any{"tasks": []map[string]any{
				{"taskKey": "interact_3min", "taskName": "使用bot交互3分钟", "taskType": "INTERACT",
					"threshold": 180, "currentProgress": 0, "completed": false, "rewarded": false, "rewardTokens": 30000},
				{"taskKey": "recharge_100", "taskName": "充值¥100", "taskType": "RECHARGE",
					"threshold": 10000, "currentProgress": 10000, "completed": true, "rewarded": refundDone, "rewardTokens": 7000000},
				{"taskKey": "task_already", "taskName": "已领取任务", "taskType": "INTERACT",
					"threshold": 60, "currentProgress": 60, "completed": true, "rewarded": true, "rewardTokens": 999},
			}},
			"tokenSummary": map[string]any{"balance": bal, "totalEarned": earned, "totalWithdrawn": withdrawn},
		})
	})

	mux.HandleFunc("POST /api/sys/checkin/do", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		if f.checkinFail {
			f.mu.Unlock()
			writeBizErr(w, 500, 1, "boom")
			return
		}
		if f.checkedIn {
			f.mu.Unlock()
			writeBizErr(w, 422, 1, "今日已签到")
			return
		}
		f.checkedIn = true
		f.balance += 100000
		f.totalEarned += 100000
		bal := f.balance
		f.mu.Unlock()
		writeOK(w, map[string]any{
			"checkInDate": "2026-12-11", "dailyReward": 100000, "milestoneReward": 0,
			"totalReward": 100000, "currentContinuousDays": 1, "tokenBalance": bal,
			"nextMilestone": map[string]any{"days": 3, "reward": 100000, "remainingDays": 2},
		})
	})

	mux.HandleFunc("POST /api/sys/checkin/task/claim", func(w http.ResponseWriter, r *http.Request) {
		key := r.URL.Query().Get("taskKey")
		f.mu.Lock()
		f.claimCalls = append(f.claimCalls, key)
		if key == "recharge_100" && !f.rewarded["recharge_100"] {
			if f.rewarded == nil {
				f.rewarded = map[string]bool{}
			}
			f.rewarded["recharge_100"] = true
			f.balance += 7000000
			f.totalEarned += 7000000
		}
		f.mu.Unlock()
		writeOK(w, nil)
	})

	mux.HandleFunc("POST /api/sys/checkin/token/withdraw", func(w http.ResponseWriter, r *http.Request) {
		var raw json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&raw)
		f.mu.Lock()
		f.withdrawCalls++
		f.withdrawRaw = string(raw)
		if f.withdrawFail {
			f.mu.Unlock()
			writeBizErr(w, 500, 1, "提现失败")
			return
		}
		withdrawn := f.balance
		f.balance = 0
		f.totalWithdrawn += withdrawn
		f.mu.Unlock()
		writeOK(w, map[string]any{
			"tokensWithdrawn": withdrawn, "cnyAmount": float64(withdrawn) / 500000,
			"tokenBalanceAfter": 0, "cnyBalanceAfter": 0.62, "tokensPerCny": 500000,
		})
	})
	return mux
}

func newTestService(t *testing.T, up *fakeUpstream) (*Service, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(up.handler())
	t.Cleanup(srv.Close)
	cfg := DefaultConfig()
	cfg.Base = srv.URL
	cfg.HTTP = srv.Client()
	cfg.Logf = func(string, ...any) {}
	svc := New(cfg, "")
	svc.Client().SetTokens("access-good", "refresh-good", time.Time{})
	return svc, srv
}

func TestSnapshotParsing(t *testing.T) {
	up := &fakeUpstream{balance: 100000, totalEarned: 100000}
	svc, _ := newTestService(t, up)

	snap, err := svc.Client().Snapshot(context.Background())
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if snap.Balance != 100000 || snap.ContinuousDays != 1 {
		t.Fatalf("余额/连续天数解析错误: %+v", snap)
	}
	if len(snap.Tasks) != 3 {
		t.Fatalf("任务数量 = %d, 期望 3", len(snap.Tasks))
	}
	if got := snap.Claimable(); len(got) != 1 || got[0].Key != "recharge_100" {
		t.Fatalf("可领取任务 = %+v, 期望只有 recharge_100", got)
	}
}

// 签到 + 领奖 + 提现：余额先 +100k（签到），再 +7M（领取充值返利任务），最后全部提现
// 到组织余额（¥14.2 = 7.1M / 500000）；提现请求体必须带 {}。
func TestRunDailyCheckInClaimWithdraw(t *testing.T) {
	up := &fakeUpstream{}
	svc, _ := newTestService(t, up)
	now := time.Date(2026, 12, 25, 9, 0, 5, 0, time.Local)
	svc.cfg.Now = func() time.Time { return now }

	out := svc.RunDaily(context.Background())
	if len(out.Errors) > 0 {
		t.Fatalf("不应有错误: %v", out.Errors)
	}
	if out.CheckIn == nil || out.CheckIn.Already || out.CheckIn.Result == nil || out.CheckIn.Result.TotalReward != 100000 {
		t.Fatalf("签到结果不对: %+v", out.CheckIn)
	}
	if len(out.Claimed) != 1 || !out.Claimed[0].OK || out.Claimed[0].TaskKey != "recharge_100" {
		t.Fatalf("领取结果不对: %+v", out.Claimed)
	}
	if out.Withdraw == nil || !out.Withdraw.OK || out.Withdraw.Result == nil {
		t.Fatalf("提现结果不对: %+v", out.Withdraw)
	}
	// 100,000（签到）+ 7,000,000（任务）= 7,100,000 tokens → ¥14.2
	if out.Withdraw.Result.TokensWithdrawn != 7100000 || out.Withdraw.Result.CnyAmount != 14.2 {
		t.Fatalf("提现数量不对: %+v", out.Withdraw.Result)
	}
	if up.withdrawCalls != 1 || up.withdrawRaw != "{}" {
		t.Fatalf("提现调用 %d 次，body=%q，期望 1 次 {}", up.withdrawCalls, up.withdrawRaw)
	}
	svc.mu.Lock()
	st := svc.state
	svc.mu.Unlock()
	if st.LastDailyDate != "2026-12-25" || st.DailyFailCount != 0 {
		t.Fatalf("每日状态不对: date=%q fails=%d", st.LastDailyDate, st.DailyFailCount)
	}
	if st.WithdrawnTokens != 7100000 || st.WithdrawnCny != 14.2 || st.LastWithdrawDate != "2026-12-25" {
		t.Fatalf("提现记录不对: %+v", st)
	}
	if up.balance != 0 {
		t.Fatalf("提现后上游余额应为 0，实际 %d", up.balance)
	}

	// 同一天再跑：已签到（幂等）+ 无任务可领 + 余额 0 → 不再调用提现接口。
	out2 := svc.RunDaily(context.Background())
	if len(out2.Errors) > 0 {
		t.Fatalf("重复日常不应报错: %v", out2.Errors)
	}
	if out2.CheckIn == nil || !out2.CheckIn.Already {
		t.Fatalf("第二次应识别为已签到: %+v", out2.CheckIn)
	}
	if out2.Withdraw == nil || out2.Withdraw.OK || out2.Withdraw.Reason != "zero" {
		t.Fatalf("余额 0 应跳过提现: %+v", out2.Withdraw)
	}
	if up.withdrawCalls != 1 {
		t.Fatalf("余额 0 时不应再调用提现接口（调用 %d 次）", up.withdrawCalls)
	}
}

// 提现失败：错误进 DailyOutcome.Errors，且不推进 LastDailyDate（当天会退避重试）。
func TestRunDailyWithdrawFailureRetries(t *testing.T) {
	up := &fakeUpstream{withdrawFail: true}
	svc, _ := newTestService(t, up)
	now := time.Date(2026, 12, 25, 9, 0, 5, 0, time.Local)
	svc.cfg.Now = func() time.Time { return now }

	out := svc.RunDaily(context.Background())
	if len(out.Errors) == 0 {
		t.Fatal("提现失败应记入 Errors")
	}
	svc.mu.Lock()
	st := svc.state
	svc.mu.Unlock()
	if st.LastDailyDate != "" || st.DailyFailCount != 1 {
		t.Fatalf("提现失败不应推进 LastDailyDate: date=%q fails=%d", st.LastDailyDate, st.DailyFailCount)
	}
	if st.WithdrawnTokens != 0 || st.WithdrawnCny != 0 {
		t.Fatalf("失败的提现不应计入已提现: %+v", st)
	}
}

// 余额为 0 时 WithdrawIfAny 不调用上游提现接口。
func TestWithdrawIfAnyZeroBalanceIsNoop(t *testing.T) {
	up := &fakeUpstream{}
	svc, _ := newTestService(t, up)
	wo, err := svc.WithdrawIfAny(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if wo.OK || wo.Reason != "zero" {
		t.Fatalf("余额 0 应返回 zero no-op: %+v", wo)
	}
	if up.withdrawCalls != 0 {
		t.Fatalf("不应调用提现接口: calls=%d", up.withdrawCalls)
	}
}

// access token 失效（401）→ 用 refresh token 换新并重试；新 token 通过 OnRotate 落盘。
func TestRefreshOn401RotatesAndSavesState(t *testing.T) {
	up := &fakeUpstream{balance: 200000}
	srv := httptest.NewServer(up.handler())
	defer srv.Close()
	path := t.TempDir() + "/welfare.json"
	cfg := DefaultConfig()
	cfg.Base, cfg.HTTP = srv.URL, srv.Client()
	cfg.Logf = func(string, ...any) {}
	svc := New(cfg, path)
	svc.Client().SetTokens("access-expired", "refresh-good", time.Time{})

	snap, err := svc.Client().Snapshot(context.Background())
	if err != nil {
		t.Fatalf("401 后应自动刷新并成功: %v", err)
	}
	if snap.Balance != 200000 {
		t.Fatalf("refresh 后快照余额 = %d，期望 200000", snap.Balance)
	}
	if up.refreshCalls != 1 {
		t.Fatalf("refresh 调用 %d 次，期望 1", up.refreshCalls)
	}
	access, refresh, _ := svc.Client().Tokens()
	if access != "fresh-token" || refresh != "refresh-good" {
		t.Fatalf("刷新后 token 不对: access=%q refresh=%q", access, refresh)
	}
	// OnRotate 已落盘新 token（重启后仍可用）。
	svc2 := New(cfg, path)
	if err := svc2.Load(); err != nil {
		t.Fatal(err)
	}
	a2, r2, _ := svc2.Client().Tokens()
	if a2 != "fresh-token" || r2 != "refresh-good" {
		t.Fatalf("落盘 token 不对: access=%q refresh=%q", a2, r2)
	}
}

// SetSession：写入新凭证并用只读快照校验后落盘；无效凭证不落盘。
func TestSetSessionValidatesAndPersists(t *testing.T) {
	up := &fakeUpstream{balance: 100000}
	srv := httptest.NewServer(up.handler())
	defer srv.Close()
	path := t.TempDir() + "/welfare.json"
	cfg := DefaultConfig()
	cfg.Base, cfg.HTTP = srv.URL, srv.Client()
	cfg.Logf = func(string, ...any) {}
	svc := New(cfg, path)

	if err := svc.SetSession(context.Background(), "bad-token", "refresh-bad", time.Time{}); err == nil {
		t.Fatal("无效 token 应校验失败")
	}
	// 校验失败不应落盘 token
	if svc2 := New(cfg, path); true {
		_ = svc2.Load()
		if svc2.HasSession() {
			t.Fatal("校验失败不应落盘会话")
		}
	}
	if err := svc.SetSession(context.Background(), "access-good", "refresh-good", time.Time{}); err != nil {
		t.Fatalf("有效凭证应保存成功: %v", err)
	}
	svc2 := New(cfg, path)
	if err := svc2.Load(); err != nil {
		t.Fatal(err)
	}
	if a, r, _ := svc2.Client().Tokens(); a != "access-good" || r != "refresh-good" {
		t.Fatalf("重启后会话不对: access=%q refresh=%q", a, r)
	}
}
