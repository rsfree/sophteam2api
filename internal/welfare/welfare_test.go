package welfare

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeUpstream 模拟 /api/sys/* 的业务语义，用于验证状态机而非网络。
type fakeUpstream struct {
	mu sync.Mutex

	checkedIn     bool
	claimCalls    []string
	reportCalls   []int
	acceptedCap   int // >0 时单次最多接受这么多秒
	todayTotal    int
	dailyLimit    int
	refreshCalls  int
	inviteBound   bool
	snapshotCalls int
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
		f.mu.Unlock()
		writeOK(w, map[string]any{
			"checkIn": map[string]any{
				"tokenBalance": 100000, "totalEarned": 100000, "totalWithdrawn": 0,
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
				{"taskKey": "interact_10min", "taskName": "使用bot交互10分钟", "taskType": "INTERACT",
					"threshold": 600, "currentProgress": 0, "completed": false, "rewarded": false, "rewardTokens": 150000},
				{"taskKey": "recharge_100", "taskName": "充值¥100", "taskType": "RECHARGE",
					"threshold": 10000, "currentProgress": 10000, "completed": true, "rewarded": false, "rewardTokens": 7000000},
				{"taskKey": "interact_30min", "taskName": "使用bot交互30分钟", "taskType": "INTERACT",
					"threshold": 1800, "currentProgress": 1800, "completed": true, "rewarded": false, "rewardTokens": 600000},
				{"taskKey": "task_already", "taskName": "已领取任务", "taskType": "INTERACT",
					"threshold": 60, "currentProgress": 60, "completed": true, "rewarded": true, "rewardTokens": 999},
			}},
			"tokenSummary": map[string]any{"balance": 100000, "totalEarned": 100000, "totalWithdrawn": 0},
		})
	})

	mux.HandleFunc("POST /api/sys/checkin/do", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		if f.checkedIn {
			f.mu.Unlock()
			writeBizErr(w, 422, 1, "今日已签到")
			return
		}
		f.checkedIn = true
		f.mu.Unlock()
		writeOK(w, map[string]any{
			"checkInDate": "2026-12-11", "dailyReward": 100000, "milestoneReward": 0,
			"totalReward": 100000, "currentContinuousDays": 1, "tokenBalance": 100000,
			"nextMilestone": map[string]any{"days": 3, "reward": 100000, "remainingDays": 2},
		})
	})

	mux.HandleFunc("POST /api/sys/checkin/task/claim", func(w http.ResponseWriter, r *http.Request) {
		key := r.URL.Query().Get("taskKey")
		f.mu.Lock()
		f.claimCalls = append(f.claimCalls, key)
		f.mu.Unlock()
		writeOK(w, nil)
	})

	mux.HandleFunc("POST /api/sys/checkin/interact/report", func(w http.ResponseWriter, r *http.Request) {
		sec, _ := strconv.Atoi(r.URL.Query().Get("durationSeconds"))
		f.mu.Lock()
		f.reportCalls = append(f.reportCalls, sec)
		accepted := sec
		if f.acceptedCap > 0 && accepted > f.acceptedCap {
			accepted = f.acceptedCap
		}
		f.todayTotal += accepted
		total, limit := f.todayTotal, f.dailyLimit
		f.mu.Unlock()
		writeOK(w, map[string]any{"todayTotal": total, "dailyLimit": limit, "accepted": accepted})
	})

	mux.HandleFunc("GET /api/sys/user/invite/code", func(w http.ResponseWriter, r *http.Request) {
		writeOK(w, map[string]any{"inviteCode": "QE747H", "inviteUrl": "https://www.sophnet.com?code=QE747H"})
	})
	mux.HandleFunc("GET /api/sys/user/invite/statistics/info", func(w http.ResponseWriter, r *http.Request) {
		writeOK(w, map[string]any{
			"totalInviteCount": 2, "monthInviteCount": 1, "rechargeCount": 1,
			"currentInviteRewardAmount": 18.5, "totalInviteRewardAmount": nil,
		})
	})
	mux.HandleFunc("GET /api/sys/user/invite/list", func(w http.ResponseWriter, r *http.Request) {
		writeOK(w, map[string]any{"pageNum": 1, "total": 0, "list": nil})
	})
	mux.HandleFunc("GET /api/sys/user/invite/code/bind/judge", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		bound := f.inviteBound
		f.mu.Unlock()
		writeOK(w, map[string]any{"isBind": bound, "bindInviteCode": nil})
	})
	mux.HandleFunc("GET /api/sys/user/invite/code/bind", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.inviteBound = true
		f.mu.Unlock()
		writeOK(w, nil)
	})
	return mux
}

func newTestService(t *testing.T, up *fakeUpstream, chat ChatFunc) (*Service, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(up.handler())
	t.Cleanup(srv.Close)
	cfg := DefaultConfig()
	cfg.Base = srv.URL
	cfg.HTTP = srv.Client()
	cfg.Logf = func(string, ...any) {}
	svc := New(cfg, chat, "")
	svc.Client().SetTokens("access-good", "refresh-good", time.Time{})
	return svc, srv
}

func TestSnapshotParsing(t *testing.T) {
	up := &fakeUpstream{dailyLimit: 7200}
	svc, _ := newTestService(t, up, nil)

	snap, err := svc.Client().Snapshot(context.Background())
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if snap.Balance != 100000 || snap.ContinuousDays != 1 {
		t.Fatalf("余额/连续天数解析错误: %+v", snap)
	}
	if len(snap.Tasks) != 5 {
		t.Fatalf("任务数量 = %d, 期望 5", len(snap.Tasks))
	}
	if got := snap.Claimable(); len(got) != 2 {
		t.Fatalf("可领取任务 = %d, 期望 2（recharge_100 + interact_30min）", len(got))
	}
}

func TestCheckInIdempotent(t *testing.T) {
	up := &fakeUpstream{dailyLimit: 7200}
	svc, _ := newTestService(t, up, nil)
	ctx := context.Background()

	first, err := svc.CheckIn(ctx)
	if err != nil {
		t.Fatalf("首次签到: %v", err)
	}
	if first.Already || first.Result == nil || first.Result.TotalReward != 100000 {
		t.Fatalf("首次签到结果异常: %+v", first)
	}

	second, err := svc.CheckIn(ctx)
	if err != nil {
		t.Fatalf("重复签到应视为成功，得到错误: %v", err)
	}
	if !second.Already {
		t.Fatalf("重复签到应标记 Already")
	}
	if svc.state.LastCheckInDate == "" {
		t.Fatalf("签到日期未记账")
	}
}

func TestClaimAllOnlyClaimable(t *testing.T) {
	up := &fakeUpstream{dailyLimit: 7200}
	svc, _ := newTestService(t, up, nil)

	out, err := svc.ClaimAll(context.Background())
	if err != nil {
		t.Fatalf("claim all: %v", err)
	}
	if len(out) != 2 {
		t.Fatalf("领取条数 = %d, 期望 2", len(out))
	}
	for _, c := range out {
		if !c.OK {
			t.Fatalf("任务 %s 领取失败: %s", c.TaskKey, c.Message)
		}
	}
	// 已领取（rewarded=true）的任务不得再打上游
	for _, k := range up.claimCalls {
		if k == "task_already" {
			t.Fatalf("已领取任务被重复提交")
		}
	}
	if svc.state.ClaimedTotal != 7600000 {
		t.Fatalf("累计领取 = %d, 期望 7600000", svc.state.ClaimedTotal)
	}
}

func TestRefreshOnUnauthorized(t *testing.T) {
	up := &fakeUpstream{dailyLimit: 7200}
	svc, _ := newTestService(t, up, nil)
	svc.Client().SetTokens("access-expired", "refresh-good", time.Time{})

	if _, err := svc.Client().Snapshot(context.Background()); err != nil {
		t.Fatalf("应自动刷新后成功: %v", err)
	}
	if up.refreshCalls != 1 {
		t.Fatalf("refresh 调用 = %d, 期望 1", up.refreshCalls)
	}
	access, refresh, _ := svc.Client().Tokens()
	if access != "fresh-token" || refresh != "refresh-good" {
		t.Fatalf("刷新后凭证未更新: %s / %s", access, refresh)
	}
}

func TestSessionNeverExceedsWallClock(t *testing.T) {
	up := &fakeUpstream{dailyLimit: 7200}
	svc, _ := newTestService(t, up, func(context.Context, string) error { return nil })

	start := time.Date(2026, 12, 11, 10, 0, 0, 0, time.Local)
	now := start
	svc.cfg.Now = func() time.Time { return now }

	ss := &session{id: "t", target: 180, startedAt: start, reportedUpTo: start, status: StatusRunning, quotaLimit: 7200}
	ctx := context.Background()

	for i := 0; i < 20; i++ {
		now = now.Add(20 * time.Second)
		cont, status := svc.step(ctx, ss)
		elapsed := int(now.Sub(start).Seconds())
		if ss.reported > elapsed {
			t.Fatalf("第 %d 拍上报 %d 秒超过真实墙钟 %d 秒", i+1, ss.reported, elapsed)
		}
		if !cont {
			if status != StatusDone {
				t.Fatalf("结束状态 = %s, 期望 done", status)
			}
			break
		}
	}
	if ss.reported != 180 {
		t.Fatalf("上报总量 = %d, 期望 180", ss.reported)
	}
}

func TestSessionFailureWindowNotCredited(t *testing.T) {
	up := &fakeUpstream{dailyLimit: 7200}
	var fail bool
	var mu sync.Mutex
	svc, _ := newTestService(t, up, func(context.Context, string) error {
		mu.Lock()
		defer mu.Unlock()
		if fail {
			return context.DeadlineExceeded
		}
		return nil
	})

	start := time.Date(2026, 12, 11, 10, 0, 0, 0, time.Local)
	now := start
	svc.cfg.Now = func() time.Time { return now }
	ss := &session{id: "t", target: 600, startedAt: start, reportedUpTo: start, status: StatusRunning, quotaLimit: 7200}
	ctx := context.Background()

	// 第 1 拍成功：0→20s 真实交互，记 20
	now = now.Add(20 * time.Second)
	svc.step(ctx, ss)
	if ss.reported != 20 {
		t.Fatalf("首拍上报 = %d, 期望 20", ss.reported)
	}

	// 第 2 拍失败：20→40s 无交互，作废
	mu.Lock()
	fail = true
	mu.Unlock()
	now = now.Add(20 * time.Second)
	svc.step(ctx, ss)
	if ss.reported != 20 {
		t.Fatalf("失败拍不应增加上报，得到 %d", ss.reported)
	}

	// 第 3 拍恢复：40→60s 记 20，总 40（而非 60）
	mu.Lock()
	fail = false
	mu.Unlock()
	now = now.Add(20 * time.Second)
	svc.step(ctx, ss)
	if ss.reported != 40 {
		t.Fatalf("恢复后上报 = %d, 期望 40（失败区间不得补记）", ss.reported)
	}
	if ss.chatFails != 1 {
		t.Fatalf("失败计数 = %d, 期望 1", ss.chatFails)
	}
}

func TestSessionHonorsServerCap(t *testing.T) {
	up := &fakeUpstream{dailyLimit: 7200, acceptedCap: 10}
	svc, _ := newTestService(t, up, func(context.Context, string) error { return nil })

	start := time.Date(2026, 12, 11, 10, 0, 0, 0, time.Local)
	now := start
	svc.cfg.Now = func() time.Time { return now }
	ss := &session{id: "t", target: 180, startedAt: start, reportedUpTo: start, status: StatusRunning, quotaLimit: 7200}
	ctx := context.Background()

	for i := 0; i < 30 && ss.reported < 180; i++ {
		now = now.Add(20 * time.Second)
		svc.step(ctx, ss)
		if ss.reported > int(now.Sub(start).Seconds()) {
			t.Fatalf("服务端限流后仍超报：reported=%d elapsed=%d", ss.reported, int(now.Sub(start).Seconds()))
		}
	}
	if ss.reported == 0 {
		t.Fatalf("限流场景下应仍有部分被接受")
	}
}

func TestInviteAggregate(t *testing.T) {
	up := &fakeUpstream{dailyLimit: 7200}
	svc, _ := newTestService(t, up, nil)

	v := svc.Invite(context.Background(), 1, 10)
	if v.Errors != nil {
		t.Fatalf("邀请聚合不应有错误: %v", v.Errors)
	}
	if v.Code == nil || v.Code.Code != "QE747H" {
		t.Fatalf("邀请码解析错误: %+v", v.Code)
	}
	if v.Stats == nil || v.Stats.TotalCount != 2 || v.Stats.CurrentReward != 18.5 {
		t.Fatalf("邀请统计解析错误: %+v", v.Stats)
	}
	if v.Users == nil || v.Users.Total != 0 {
		t.Fatalf("邀请列表解析错误: %+v", v.Users)
	}
	if v.Bind == nil || v.Bind.Bound {
		t.Fatalf("绑码状态应未绑定: %+v", v.Bind)
	}

	if err := svc.BindInviteCode(context.Background(), "0OZF0W"); err != nil {
		t.Fatalf("绑定邀请码失败: %v", err)
	}
	if again := svc.Invite(context.Background(), 1, 10); again.Bind == nil || !again.Bind.Bound {
		t.Fatalf("绑定后状态未更新")
	}
}

func TestQuotaProbeDoesNotChangeState(t *testing.T) {
	up := &fakeUpstream{dailyLimit: 7200, todayTotal: 75}
	svc, _ := newTestService(t, up, nil)

	q, err := svc.quota(context.Background(), true)
	if err != nil {
		t.Fatalf("quota: %v", err)
	}
	if q.TodayTotal != 75 || q.DailyLimit != 7200 || q.Accepted != 0 {
		t.Fatalf("quota 探测结果错误: %+v", q)
	}
	if up.todayTotal != 75 {
		t.Fatalf("report(0) 不应改变上游计数，得到 %d", up.todayTotal)
	}
}

func TestIsAlreadyCheckedIn(t *testing.T) {
	e := &APIError{HTTPStatus: 422, Code: "BUSINESS_FAIL", Message: "今日已签到"}
	if !IsAlreadyCheckedIn(e) {
		t.Fatalf("应识别为已签到")
	}
	if IsAlreadyCheckedIn(&APIError{HTTPStatus: 500, Message: "服务器繁忙"}) {
		t.Fatalf("500 不应识别为已签到")
	}
}

func TestParseTime(t *testing.T) {
	cases := map[string]bool{
		"2026-12-11T22:42:02.559+08:00": true,
		"2026-12-11T14:42:02Z":          true,
		"":                              false,
		"not-a-time":                    false,
	}
	for in, ok := range cases {
		if got := !parseTime(in).IsZero(); got != ok {
			t.Fatalf("parseTime(%q) = %v, 期望 %v", in, got, ok)
		}
	}
}

func TestBindRequiresExplicitCode(t *testing.T) {
	svc, _ := newTestService(t, &fakeUpstream{}, nil)
	if err := svc.BindInviteCode(context.Background(), ""); err == nil ||
		!strings.Contains(err.Error(), "不能为空") {
		t.Fatalf("空邀请码应被拒绝，得到 %v", err)
	}
}
