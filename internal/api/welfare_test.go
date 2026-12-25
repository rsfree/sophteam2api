package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rsfree/sophteam2api/internal/welfare"
)

// fakeWelfareUpstream 福利中心接口替身（签到 / 领奖 / 提现 / 快照 / 刷新）。
type fakeWelfareUpstream struct {
	mu             sync.Mutex
	checkedIn      bool
	balance        int64
	totalEarned    int64
	totalWithdrawn int64
	withdrawCalls  int
	withdrawRaw    string
	refreshCalls   int
}

func (f *fakeWelfareUpstream) handler() http.Handler {
	mux := http.NewServeMux()
	ok := func(w http.ResponseWriter, result any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"status": 0, "message": "请求成功", "result": result})
	}
	authed := func(r *http.Request) bool {
		a := r.Header.Get("Authorization")
		return a == "Bearer access-good" || a == "Bearer fresh-token"
	}
	mux.HandleFunc("POST /api/sys/login/refresh", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.refreshCalls++
		f.mu.Unlock()
		if body["refreshToken"] != "refresh-good" {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{"status": 10023, "message": "refresh token is not valid", "error": map[string]any{"code": "REFRESH_TOKEN_EXPIRED"}})
			return
		}
		ok(w, map[string]any{"token": "fresh-token", "refreshToken": "refresh-good-2", "expires": time.Now().Add(time.Hour).Format(time.RFC3339)})
	})
	mux.HandleFunc("GET /api/sys/checkin/welfare", func(w http.ResponseWriter, r *http.Request) {
		if !authed(r) {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{"status": 10023, "message": "token invalid"})
			return
		}
		f.mu.Lock()
		checked, bal, earned, withdrawn := f.checkedIn, f.balance, f.totalEarned, f.totalWithdrawn
		f.mu.Unlock()
		ok(w, map[string]any{
			"checkIn": map[string]any{
				"tokenBalance": bal, "totalEarned": earned, "totalWithdrawn": withdrawn,
				"todayCheckedIn": checked, "currentContinuousDays": 2, "totalCheckInDays": 3,
				"todayPotentialReward": map[string]any{"dailyReward": 100000, "milestoneReward": 0},
				"nextMilestone":        map[string]any{"days": 3, "reward": 100000, "remainingDays": 1},
				"monthlyCalendar":      []map[string]any{},
			},
			"dailyTasks": map[string]any{"tasks": []map[string]any{
				{"taskKey": "interact_3min", "taskName": "使用bot交互3分钟", "taskType": "INTERACT",
					"threshold": 180, "currentProgress": 0, "completed": false, "rewarded": false, "rewardTokens": 30000},
			}},
			"tokenSummary": map[string]any{"balance": bal, "totalEarned": earned, "totalWithdrawn": withdrawn},
		})
	})
	mux.HandleFunc("POST /api/sys/checkin/do", func(w http.ResponseWriter, r *http.Request) {
		if !authed(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		if f.checkedIn {
			f.mu.Unlock()
			w.WriteHeader(http.StatusUnprocessableEntity)
			_ = json.NewEncoder(w).Encode(map[string]any{"status": 1, "message": "今日已签到", "error": map[string]any{"code": "BUSINESS_FAIL", "message": "今日已签到"}})
			return
		}
		f.checkedIn = true
		f.balance += 100000
		f.totalEarned += 100000
		f.mu.Unlock()
		ok(w, map[string]any{
			"checkInDate": "2026-12-25", "dailyReward": 100000, "milestoneReward": 0, "totalReward": 100000,
			"currentContinuousDays": 2, "tokenBalance": 100000, "nextMilestone": map[string]any{"days": 3, "reward": 100000, "remainingDays": 1},
		})
	})
	mux.HandleFunc("POST /api/sys/checkin/token/withdraw", func(w http.ResponseWriter, r *http.Request) {
		if !authed(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var raw json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&raw)
		f.mu.Lock()
		f.withdrawCalls++
		f.withdrawRaw = string(raw)
		withdrawn := f.balance
		f.balance = 0
		f.totalWithdrawn += withdrawn
		f.mu.Unlock()
		ok(w, map[string]any{
			"tokensWithdrawn": withdrawn, "cnyAmount": float64(withdrawn) / 500000,
			"tokenBalanceAfter": 0, "cnyBalanceAfter": -0.62, "tokensPerCny": 500000,
		})
	})
	return mux
}

func newWelfareAPIServer(t *testing.T) (*fakeWelfareUpstream, *Server, *http.ServeMux) {
	t.Helper()
	up := &fakeWelfareUpstream{}
	ts := httptest.NewServer(up.handler())
	t.Cleanup(ts.Close)
	cfg := welfare.DefaultConfig()
	cfg.Base, cfg.HTTP, cfg.Logf = ts.URL, ts.Client(), func(string, ...any) {}
	svc := welfare.New(cfg, t.TempDir()+"/welfare.json")
	s := &Server{AdminKey: "adm", Welfare: svc}
	mux := http.NewServeMux()
	s.registerWelfare(mux, "/panel/api")
	return up, s, mux
}

func welfareReq(t *testing.T, mux *http.ServeMux, method, path, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	return rr
}

// 未授权 401 / 未启用 503 / 未配置会话 409。
func TestWelfareGuards(t *testing.T) {
	_, s, mux := newWelfareAPIServer(t)
	if rr := welfareReq(t, mux, "GET", "/panel/api/welfare", "wrong", ""); rr.Code != http.StatusUnauthorized {
		t.Fatalf("错误 key 应 401，得到 %d", rr.Code)
	}
	if rr := welfareReq(t, mux, "POST", "/panel/api/welfare/session", "wrong", `{}`); rr.Code != http.StatusUnauthorized {
		t.Fatalf("session 错误 key 应 401，得到 %d", rr.Code)
	}
	if rr := welfareReq(t, mux, "GET", "/panel/api/welfare", "adm", ""); rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "未配置会话凭证") {
		t.Fatalf("未配置会话应 409，得到 %d %s", rr.Code, rr.Body.String())
	}
	// 未启用（Welfare=nil）→ 503。
	s2 := &Server{AdminKey: "adm"}
	mux2 := http.NewServeMux()
	s2.registerWelfare(mux2, "/panel/api")
	if rr := welfareReq(t, mux2, "GET", "/panel/api/welfare", "adm", ""); rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("未启用应 503，得到 %d", rr.Code)
	}
	_ = s
}

// 整段 authorized-token cookie（含 refreshToken）→ 保存会话并校验；之后 status / daily / withdraw 全链路。
func TestWelfareSessionDailyAndWithdraw(t *testing.T) {
	up, s, mux := newWelfareAPIServer(t)

	origin := "https://www.sophnet.com"
	payload := `{"accessToken":"access-good","refreshToken":"refresh-good","expires":4070908800000,"userId":217041}`
	body, _ := json.Marshal(map[string]string{"cookie": "a=1; authorized-token=" + url.QueryEscape(payload) + "; b=2"})
	rr := welfareReq(t, mux, "POST", "/panel/api/welfare/session", "adm", string(body))
	if rr.Code != http.StatusOK {
		t.Fatalf("session 保存失败: %d %s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), `"has_refresh":true`) {
		t.Fatalf("session 响应应含 has_refresh=true: %s", rr.Body.String())
	}
	if ws := s.Welfare.WebSession(); ws.AccessTail != "good" || ws.ExpiresAt.IsZero() {
		t.Fatalf("会话未保存: %+v", ws)
	}

	// status：返回快照
	rr = welfareReq(t, mux, "GET", "/panel/api/welfare", "adm", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("status: %d %s", rr.Code, rr.Body.String())
	}
	var st struct {
		Snapshot  welfare.Snapshot       `json:"snapshot"`
		Scheduler welfare.SchedulerView  `json:"scheduler"`
		Session   welfare.WebSessionView `json:"session"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st.Snapshot.TotalCheckInDays != 3 || len(st.Snapshot.Tasks) != 1 || !st.Scheduler.AutoWithdraw || !st.Session.HasRefresh {
		t.Fatalf("status 响应异常: %s", rr.Body.String())
	}

	// 手动签到 → outcome.result.total_reward=100000；重复签到 → already=true
	rr = welfareReq(t, mux, "POST", "/panel/api/welfare/checkin", "adm", "{}")
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"total_reward":100000`) {
		t.Fatalf("checkin: %d %s", rr.Code, rr.Body.String())
	}
	rr = welfareReq(t, mux, "POST", "/panel/api/welfare/checkin", "adm", "{}")
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"already":true`) {
		t.Fatalf("重复 checkin 应幂等: %d %s", rr.Code, rr.Body.String())
	}

	// 提现：余额 100000 → tokens 100000 / ¥0.2；再提现 → ok=false reason=zero，上游只被调用一次
	rr = welfareReq(t, mux, "POST", "/panel/api/welfare/withdraw", "adm", "{}")
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"tokens_withdrawn":100000`) || !strings.Contains(rr.Body.String(), `"cny_amount":0.2`) {
		t.Fatalf("withdraw: %d %s", rr.Code, rr.Body.String())
	}
	rr = welfareReq(t, mux, "POST", "/panel/api/welfare/withdraw", "adm", "{}")
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"reason":"zero"`) {
		t.Fatalf("余额 0 再提现应 ok=false/zero: %d %s", rr.Code, rr.Body.String())
	}
	if up.withdrawCalls != 1 || up.withdrawRaw != "{}" {
		t.Fatalf("提现应只调用上游 1 次且 body={}: calls=%d raw=%q", up.withdrawCalls, up.withdrawRaw)
	}

	// 一键日常：第二天（把时间推到次日之前模拟）：直接调 daily —— 已签到 + 无任务 + 余额 0 → 全成功
	rr = welfareReq(t, mux, "POST", "/panel/api/welfare/daily", "adm", "{}")
	if rr.Code != http.StatusOK {
		t.Fatalf("daily: %d %s", rr.Code, rr.Body.String())
	}
	var daily struct {
		OK      bool                 `json:"ok"`
		Outcome welfare.DailyOutcome `json:"outcome"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &daily); err != nil {
		t.Fatal(err)
	}
	if !daily.OK || len(daily.Outcome.Errors) != 0 || daily.Outcome.Withdraw == nil || daily.Outcome.Withdraw.Reason != "zero" {
		t.Fatalf("daily 响应异常: %s", rr.Body.String())
	}
	_ = origin
}

// 上游会话失效（401 且 refresh 也失败）→ 502/401 语义映射（401 + hint）。
func TestWelfareUpstreamAuthFailure(t *testing.T) {
	_, s, mux := newWelfareAPIServer(t)
	// 写入一个无效会话（绕过校验：直接 SetTokens）
	s.Welfare.Client().SetTokens("bad-access", "bad-refresh", time.Time{})
	rr := welfareReq(t, mux, "GET", "/panel/api/welfare", "adm", "")
	if rr.Code != http.StatusUnauthorized || !strings.Contains(rr.Body.String(), "会话已失效") {
		t.Fatalf("上游鉴权失败应 401 + hint，得到 %d %s", rr.Code, rr.Body.String())
	}
}
