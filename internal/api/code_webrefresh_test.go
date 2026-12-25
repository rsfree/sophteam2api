package api

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rsfree/sophteam2api/internal/codepool"
	"github.com/rsfree/sophteam2api/internal/onboard"
	"github.com/rsfree/sophteam2api/internal/sat"
)

// parseWebAuth：整段 cookie（authorized-token 值为 URL 编码 JSON）、裸 JSON、纯 access token
// 都要能解析；refreshToken 只有 JSON 形态才带得出来。
func TestParseWebAuth(t *testing.T) {
	payload := `{"accessToken":"at-1","refreshToken":"rt-1","expires":4070908800000,"userId":19261740496}`
	cases := []struct {
		name, in, access, refresh string
		hasExpires                bool
	}{
		{"cookie-encoded", "foo=1; authorized-token=" + url.QueryEscape(payload) + "; bar=2", "at-1", "rt-1", true},
		{"json", payload, "at-1", "rt-1", true},
		{"raw-token", "at-plain", "at-plain", "", false},
		{"bearer", "Bearer at-plain", "at-plain", "", false},
	}
	for _, c := range cases {
		got := parseWebAuth(c.in)
		if got.AccessToken != c.access || got.RefreshToken != c.refresh {
			t.Errorf("%s: parseWebAuth = {access:%q refresh:%q}，期望 {%q %q}", c.name, got.AccessToken, got.RefreshToken, c.access, c.refresh)
		}
		if c.hasExpires && got.Expires.UnixMilli() != 4070908800000 {
			t.Errorf("%s: expires = %v，期望毫秒时间戳 4070908800000", c.name, got.Expires)
		}
		if !c.hasExpires && !got.Expires.IsZero() {
			t.Errorf("%s: 不应解析出 expires: %v", c.name, got.Expires)
		}
	}
}

// Web 会话自动刷新：refreshToken 换新（一次性轮换）→ 立刻写回并落盘 → 用新 accessToken
// 查余额写快照；只刷调度窗口内的账号，窗口外的账号不动。
func TestWebQuotaRefreshRotatesAndUpdatesQuota(t *testing.T) {
	var refreshCalls int
	var gotRefresh, gotBearer string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/sys/login/refresh":
			var body struct {
				RefreshToken string `json:"refreshToken"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			refreshCalls++
			gotRefresh = body.RefreshToken
			if body.RefreshToken != "rt-1" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"status":401,"code":"invalid_refresh_token","message":"refresh token 已失效"}`))
				return
			}
			_, _ = w.Write([]byte(`{"status":0,"result":{"token":"at-2","expires":4070908800000,"refreshToken":"rt-2","refreshExpires":4070908800000}}`))
		case "/api/orgs/joined-org":
			gotBearer = r.Header.Get("Authorization")
			if gotBearer != "Bearer at-2" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"status":0,"result":{"list":[{"id":300620,"name":"个人团队","orgType":"individual","isSpecificOrg":true}]}}`))
		case "/api/orgs/300620/token-plan/account":
			_, _ = w.Write([]byte(`{"status":0,"result":{"accountId":1,"planCode":"REWARD","quotaCredits":2400,"remainCredits":2400,"status":"ACTIVE"}}`))
		case "/api/orgs/300620/balance":
			_, _ = w.Write([]byte(`{"status":0,"result":{"currentBalance":106.98,"currentBalanceWithoutGift":-11.94,"currentGiftBalance":18.92,"creditLimit":100,"currentDebt":0,"creditLimitScope":"SOPHTEAM"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer up.Close()

	dir := t.TempDir()
	pool := codepool.New(dir, sat.Config{}, &fakeSAT{tok: "sat-p1", logged: true}, "p1")
	p2, err := pool.Add("p2", &fakeSAT{tok: "sat-p2", logged: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := pool.SetSchedule(codepool.ScheduleFill, 1); err != nil { // 调度窗口只 p1
		t.Fatal(err)
	}
	stale := time.Now().Add(-2 * time.Hour).Format(time.RFC3339)
	pool.SetWebSession("primary", codepool.WebSession{AccessToken: "at-1", RefreshToken: "rt-1", UpdatedAt: stale})
	pool.SetWebSession(p2.ID, codepool.WebSession{AccessToken: "at-x", RefreshToken: "rt-x", UpdatedAt: stale})

	s := &Server{AdminKey: "adm", Onboard: onboard.NewClient(up.URL, up.Client()), CodePool: pool}
	if n := s.WebQuotaRefreshOnce(context.Background(), 30*time.Minute); n != 1 {
		t.Fatalf("本轮刷新成功数 = %d，期望 1", n)
	}
	if refreshCalls != 1 || gotRefresh != "rt-1" {
		t.Fatalf("refresh 调用 %d 次，收到 refreshToken=%q，期望 1 次 rt-1", refreshCalls, gotRefresh)
	}
	if gotBearer != "Bearer at-2" {
		t.Fatalf("查余额应使用新 accessToken at-2，实际 Authorization=%q", gotBearer)
	}
	// 1) 一次性 refreshToken 已轮换并写回
	ws, _ := pool.WebSession("primary")
	if ws.AccessToken != "at-2" || ws.RefreshToken != "rt-2" || ws.Disabled || ws.Error != "" {
		t.Fatalf("Web 会话未按预期轮换: %+v", ws)
	}
	// 2) 窗口外账号不受影响
	if ws2, _ := pool.WebSession(p2.ID); ws2.RefreshToken != "rt-x" || ws2.AccessToken != "at-x" {
		t.Fatalf("窗口外账号不应被刷新: %+v", ws2)
	}
	// 3) 快照已更新 + 视图 Web 字段
	var v codepool.View
	for _, x := range pool.List() {
		if x.ID == "primary" {
			v = x
		}
	}
	if v.Prepaid == nil || math.Abs(*v.Prepaid-6.98) > 1e-6 || math.Abs(v.Balance-106.98) > 1e-9 || v.CreditLimit != 100 {
		t.Fatalf("余额快照不对: prepaid=%v balance=%v credit=%v", v.Prepaid, v.Balance, v.CreditLimit)
	}
	if !v.WebRefresh || v.WebAt == "" || v.WebError != "" {
		t.Fatalf("视图 Web 字段不对: %+v", v)
	}
	// 4) 轮换后的 refreshToken 已落盘（重启后仍是新值）
	reload := codepool.New(dir, sat.Config{}, &fakeSAT{tok: "sat-p1", logged: true}, "p1")
	if err := reload.Load(); err != nil {
		t.Fatal(err)
	}
	if ws3, ok := reload.WebSession("primary"); !ok || ws3.RefreshToken != "rt-2" || ws3.AccessToken != "at-2" {
		t.Fatalf("重启后 Web 会话应保留轮换后的值: %+v ok=%v", ws3, ok)
	}
}

// refreshToken 被上游拒绝（401）→ 标记 disabled：视图 WebRefresh=false 带错误，下一轮不再重试。
func TestWebQuotaRefreshDisablesDeadToken(t *testing.T) {
	refreshCalls := 0
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/sys/login/refresh" {
			refreshCalls++
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"status":401,"code":"invalid_refresh_token","message":"refresh token 已失效"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer up.Close()

	pool := codepool.New(t.TempDir(), sat.Config{}, &fakeSAT{tok: "sat-p1", logged: true}, "p1")
	pool.SetWebSession("primary", codepool.WebSession{RefreshToken: "rt-dead", UpdatedAt: time.Now().Add(-3 * time.Hour).Format(time.RFC3339)})
	s := &Server{AdminKey: "adm", Onboard: onboard.NewClient(up.URL, up.Client()), CodePool: pool}
	if n := s.WebQuotaRefreshOnce(context.Background(), 30*time.Minute); n != 0 {
		t.Fatalf("失效 refreshToken 不应算刷新成功，得到 %d", n)
	}
	if refreshCalls != 1 {
		t.Fatalf("refresh 调用 %d 次，期望 1", refreshCalls)
	}
	ws, _ := pool.WebSession("primary")
	if !ws.Disabled || !strings.Contains(ws.Error, "401") {
		t.Fatalf("失效的 refreshToken 应标 disabled 并记录错误: %+v", ws)
	}
	var v codepool.View
	for _, x := range pool.List() {
		if x.ID == "primary" {
			v = x
		}
	}
	if v.WebRefresh || v.WebError == "" {
		t.Fatalf("disabled 账号视图应 WebRefresh=false 且带 WebError: %+v", v)
	}
	// 第二轮：disabled 的账号不再作为目标 → 不再打上游
	_ = s.WebQuotaRefreshOnce(context.Background(), 30*time.Minute)
	if refreshCalls != 1 {
		t.Fatalf("disabled 后不应继续重试（refreshCalls=%d）", refreshCalls)
	}
}

// 「补额度」贴整段 authorized-token cookie（含 refreshToken）→ 保存 Web 会话（可自动刷新）；
// 只贴 access_token 时不覆盖已存的 refreshToken。
func TestCodeAccountQuotaSavesWebSession(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/orgs/joined-org":
			_, _ = w.Write([]byte(`{"status":0,"result":{"list":[{"id":300620,"name":"个人团队","orgType":"individual","isSpecificOrg":true}]}}`))
		case "/api/orgs/300620/token-plan/account":
			_, _ = w.Write([]byte(`{"status":0,"result":{"accountId":1,"planCode":"REWARD","quotaCredits":2400,"remainCredits":2400,"status":"ACTIVE"}}`))
		case "/api/orgs/300620/balance":
			_, _ = w.Write([]byte(`{"status":0,"result":{"currentBalance":106.83,"currentBalanceWithoutGift":-11.94,"currentGiftBalance":18.78,"creditLimit":100,"currentDebt":0,"creditLimitScope":"SOPHTEAM"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer up.Close()

	pool := codepool.New(t.TempDir(), sat.Config{}, &fakeSAT{tok: "sat-1", logged: true}, "p1")
	s := &Server{AdminKey: "adm", Onboard: onboard.NewClient(up.URL, up.Client()), CodePool: pool}
	mux := http.NewServeMux()
	s.registerCodeCredential(mux, "/panel/api")

	post := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/panel/api/code/accounts/primary/quota", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer adm")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	payload := `{"accessToken":"at-web","refreshToken":"rt-web","expires":4070908800000,"userId":19261740496}`
	cookie := "id=1; authorized-token=" + url.QueryEscape(payload) + "; foo=bar"
	rec := post(`{"access_token":` + strconv.Quote(cookie) + `}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"web_refresh":true`) {
		t.Fatalf("响应应带 web_refresh=true: %s", rec.Body.String())
	}
	ws, ok := pool.WebSession("primary")
	if !ok || ws.AccessToken != "at-web" || ws.RefreshToken != "rt-web" || ws.UpdatedAt == "" {
		t.Fatalf("应保存解析出的 Web 会话: %+v ok=%v", ws, ok)
	}
	if ws.ExpiresAt == "" {
		t.Fatalf("应保存 expires: %+v", ws)
	}

	// 只贴 access_token：刷新余额成功，但不覆盖已存的 refreshToken。
	rec = post(`{"access_token":"at-web2"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("只贴 access_token status=%d body=%s", rec.Code, rec.Body.String())
	}
	ws2, _ := pool.WebSession("primary")
	if ws2.AccessToken != "at-web2" || ws2.RefreshToken != "rt-web" {
		t.Fatalf("只贴 access_token 不应覆盖已有 refreshToken: %+v", ws2)
	}
}
