package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rsfree/sophteam2api/internal/onboard"
	"github.com/rsfree/sophteam2api/internal/pool"
)

type onboardHarness struct {
	srv      *Server
	upstream *httptest.Server
	mux      *http.ServeMux
	loginHit *int32
}

func newOnboardHarness(t *testing.T, handler http.HandlerFunc) *onboardHarness {
	t.Helper()
	var loginHit int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/sys/login/code" {
			loginHit++
		}
		handler(w, r)
	}))
	t.Cleanup(up.Close)

	p := pool.New(pool.DefaultConfig(), "")
	s := &Server{
		AdminKey: "test-key",
		Pool:     p,
		Upstream: up.URL + "/api/open-apis",
		Onboard:  onboard.NewClient(up.URL, up.Client()),
	}
	mux := http.NewServeMux()
	s.registerOnboard(mux, "/panel/api")
	return &onboardHarness{srv: s, upstream: up, mux: mux, loginHit: &loginHit}
}

func (h *onboardHarness) post(t *testing.T, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/panel/api/onboard", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer test-key")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.mux.ServeHTTP(rec, req)
	return rec
}

func okPlatform(t *testing.T) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/sys/login/code":
			_, _ = w.Write([]byte(`{"status":0,"result":{"token":"eyJhbGciOiJIUzI1NiJ9.session.token","refreshToken":"rf-0123456789abcdef","expires":"2026-12-14T20:00:00+08:00"}}`))
		case "/api/sys/user/me":
			_, _ = w.Write([]byte(`{"status":0,"result":{"userId":217041,"name":"用户5314","phone":"138****0000"}}`))
		case "/api/orgs/joined-org":
			_, _ = w.Write([]byte(`{"status":0,"result":[{"orgId":249796,"orgName":"个体组织"}]}`))
		case "/api/orgs/249796/projects":
			_, _ = w.Write([]byte(`{"status":0,"result":{"content":[{"id":457699,"name":"Individual"}]}}`))
		case "/api/projects/457699/apikey":
			_, _ = w.Write([]byte(`{"status":0,"result":{"apiKey":"3ae_onboardcreatedkey0123456789","apiKeyId":12}}`))
		case "/api/open-apis/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"GLM-5.2"},{"id":"Qwen4-Max"},{"id":"DeepSeek-v3"}]}`))
		case "/api/orgs/249796/balance":
			_, _ = w.Write([]byte(`{"status":0,"result":{"currentBalance":12.5,"currentDebt":0}}`))
		case "/api/orgs/249796/token-plan/account":
			_, _ = w.Write([]byte(`{"status":0,"result":{"planCode":"REWARD","quotaCredits":2200,"remainCredits":2199,"status":"ACTIVE"}}`))
		case "/api/orgs/249796/token-plan/keys":
			_, _ = w.Write([]byte(`{"status":0,"result":{"apiKeyId":367196,"apiKey":"stkp-masked***abcd","planCode":"REWARD"}}`))
		case "/api/open-apis/sophcode-cli/auth/device":
			_, _ = w.Write([]byte(`{"device_code":"dev-123","user_code":"ABCD-EFGH","expires_in":600,"interval":5}`))
		case "/api/open-apis/sophcode-cli/auth/device/authorization/approve":
			_, _ = w.Write([]byte(`{"status":0,"result":true}`))
		case "/api/open-apis/sophcode-cli/auth/device/token":
			_, _ = w.Write([]byte(`{"access_token":"sat-access-0123456789","refresh_token":"sat-refresh-0123456789","expires_in":3600}`))
		case "/api/orgs/249796/token-plan/keys/reveal":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["apiKeyId"] != float64(367196) {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"status":1,"message":"apiKeyId 必须是数字"}`))
				return
			}
			_, _ = w.Write([]byte(`{"status":0,"result":{"apiKeyId":367196,"apiKey":"stkp-revealed0123456789abcdefghij","planCode":"REWARD"}}`))
		default:
			http.NotFound(w, r)
		}
	}
}

func TestOnboardHappyPath(t *testing.T) {
	h := newOnboardHarness(t, okPlatform(t))
	rec := h.post(t, `{"phone":"13800000000","code":"123456"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		OK          bool               `json:"ok"`
		Key         onboard.CreatedKey `json:"key"`
		ModelsCount int                `json:"models_count"`
		Org         onboard.Org        `json:"org"`
		Project     onboard.Project    `json:"project"`
		Account     map[string]any     `json:"account"`
		Balance     map[string]any     `json:"balance"`
		PlanKeys    []onboard.PlanKey  `json:"plan_keys"`
		Code        map[string]any     `json:"code"`
		Warnings    []string           `json:"warnings"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if !out.OK || out.Key.APIKey == "" {
		t.Fatalf("未取到 key: %s", rec.Body.String())
	}
	if out.Org.ID != "249796" || out.Project.ID != "457699" {
		t.Fatalf("组织/项目解析不对: %+v %+v", out.Org, out.Project)
	}
	if out.ModelsCount != 3 {
		t.Fatalf("models_count=%d", out.ModelsCount)
	}
	if out.Account == nil {
		t.Fatal("密钥未入池")
	}
	if out.Balance == nil {
		t.Fatal("余额未读取")
	}
	for _, w := range out.Warnings {
		if strings.Contains(w, "公开模型") {
			t.Fatalf("不该出现无服务告警: %v", out.Warnings)
		}
	}
	if len(out.PlanKeys) != 1 || !out.PlanKeys[0].Revealed || out.PlanKeys[0].APIKey == "" {
		t.Fatalf("stkp 明文未取到: %+v", out.PlanKeys)
	}
	if out.PlanKeys[0].AccountID == "" {
		t.Fatalf("stkp 未入池: %+v", out.PlanKeys[0])
	}
	if out.Code == nil || out.Code["access_token"] != "sat-access-0123456789" || out.Code["refresh_token"] != "sat-refresh-0123456789" {
		t.Fatalf("code 凭证未取到: %+v", out.Code)
	}
	if len(h.srv.Pool.View()) != 2 {
		t.Fatalf("池内账号数=%d，期望 2（按量 + stkp）", len(h.srv.Pool.View()))
	}
}

func TestOnboardNoOrg(t *testing.T) {
	h := newOnboardHarness(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/sys/login/code" {
			_, _ = w.Write([]byte(`{"status":0,"result":{"token":"eyJhbGciOiJIUzI1NiJ9.session.token"}}`))
			return
		}
		if r.URL.Path == "/api/orgs/joined-org" {
			_, _ = w.Write([]byte(`{"status":0,"result":[]}`))
			return
		}
		http.NotFound(w, r)
	})
	// 显式关闭自动建组织：应维持旧的 409 no_org 语义（自动创建由
	// TestOnboardRegistersNewAccount 覆盖）
	rec := h.post(t, `{"phone":"13800000000","code":"123456","create_org":false}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out["stage"] != "org" || out["code"] != "no_org" {
		t.Fatalf("错误语义不对: %s", rec.Body.String())
	}
}

func TestOnboardKeyForbidden(t *testing.T) {
	h := newOnboardHarness(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/orgs/joined-org":
			_, _ = w.Write([]byte(`{"status":0,"result":[{"orgId":249796}]}`))
		case "/api/orgs/249796/projects":
			_, _ = w.Write([]byte(`{"status":0,"result":[{"projectId":457699,"name":"Individual"}]}`))
		case "/api/projects/457699/apikey":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"status":403,"code":"NO_PERMISSION","message":"仅组织管理员可创建密钥"}`))
		default:
			http.NotFound(w, r)
		}
	})
	rec := h.post(t, `{"access_token":"eyJhbGciOiJIUzI1NiJ9.session.token"}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out["stage"] != "key" || out["code"] != "NO_PERMISSION" {
		t.Fatalf("错误语义不对: %s", rec.Body.String())
	}
	if len(h.srv.Pool.View()) != 0 {
		t.Fatal("失败时不应入池")
	}
	if *h.loginHit != 0 {
		t.Fatal("给了 access_token 就不该再调登录")
	}
}

func TestOnboardMissingCredential(t *testing.T) {
	h := newOnboardHarness(t, okPlatform(t))
	rec := h.post(t, `{}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestOnboardRefreshOnly(t *testing.T) {
	h := newOnboardHarness(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/sys/login/refresh":
			_, _ = w.Write([]byte(`{"status":0,"result":{"token":"eyJhbGciOiJIUzI1NiJ9.refreshed.token","refreshToken":"rf-next","expires":"2026-12-14T22:00:00+08:00"}}`))
		case "/api/orgs/joined-org":
			_, _ = w.Write([]byte(`{"status":0,"result":[{"orgId":249796}]}`))
		case "/api/orgs/249796/projects":
			_, _ = w.Write([]byte(`{"status":0,"result":[{"id":457699}]}`))
		case "/api/projects/457699/apikey":
			_, _ = w.Write([]byte(`{"status":0,"result":{"apiKey":"3ae_refreshpath0123456789abcdef"}}`))
		case "/api/open-apis/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"a"},{"id":"b"},{"id":"c"}]}`))
		default:
			http.NotFound(w, r)
		}
	})
	rec := h.post(t, `{"refresh_token":"rf-old"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if *h.loginHit != 0 {
		t.Fatal("refresh 路径不应调用登录接口")
	}
	if !strings.Contains(rec.Body.String(), "3ae_refreshpath") {
		t.Fatalf("未取到 key: %s", rec.Body.String())
	}
}

func TestPickOrgPrefersPersonalTeam(t *testing.T) {
	orgs := []onboard.Org{
		{ID: "24489", Name: "x"},
		{ID: "53751", Name: "个人团队", Type: "individual", Specific: true},
	}
	got, err := pickOrg(orgs, "")
	if err != nil || got.ID != "53751" {
		t.Fatalf("应默认选个人团队，得到 %+v err=%v", got, err)
	}
	if _, err := pickOrg([]onboard.Org{{ID: "1"}, {ID: "2"}}, ""); err == nil {
		t.Fatal("多个非个人组织应报 org_ambiguous")
	}
}
