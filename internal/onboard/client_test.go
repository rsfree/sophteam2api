package onboard

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLogin(t *testing.T) {
	var got map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/sys/login/code" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"status":0,"result":{"token":"eyJhbGciOiJIUzI1NiJ9.mock.token","refreshToken":"rf-0123456789abcdef","expires":"2026-12-14T20:00:00+08:00"}}`))
	}))
	defer srv.Close()

	c := NewClient(srv.URL, srv.Client())
	sess, err := c.Login(context.Background(), "13800000000", "123456")
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if got["phoneNumber"] != "13800000000" || got["code"] != "123456" || got["business"] != "0" {
		t.Fatalf("登录请求体不对: %v", got)
	}
	if _, hasPhone := got["phone"]; hasPhone {
		t.Fatalf("不应发送 phone 字段（实测只认 phoneNumber）: %v", got)
	}
	if sess.AccessToken != "eyJhbGciOiJIUzI1NiJ9.mock.token" || sess.RefreshToken != "rf-0123456789abcdef" {
		t.Fatalf("解析出的凭证不对: %+v", sess)
	}
	if sess.Expires.IsZero() {
		t.Fatal("expires 未解析")
	}
}

func TestLoginBusinessError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"status":1,"message":"短信验证码不能为空","request_id":"req-1"}`))
	}))
	defer srv.Close()

	_, err := NewClient(srv.URL, srv.Client()).Login(context.Background(), "13800000000", "123456")
	if err == nil || !strings.Contains(err.Error(), "短信验证码不能为空") {
		t.Fatalf("期望业务错误，得到 %v", err)
	}
}

func TestOrgsAndProjectsShapes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/orgs/joined-org":
			// 数组形态
			_, _ = w.Write([]byte(`{"status":0,"result":[{"orgId":249796,"orgName":"个体组织"}]}`))
		case "/api/orgs/249796/projects":
			// Spring Page 形态，且 id 是数字
			_, _ = w.Write([]byte(`{"status":0,"result":{"content":[{"id":457699,"name":"Individual"}],"totalElements":1}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := NewClient(srv.URL, srv.Client())
	orgs, err := c.Orgs(context.Background(), "tok")
	if err != nil || len(orgs) != 1 || orgs[0].ID != "249796" || orgs[0].Name != "个体组织" {
		t.Fatalf("orgs: %+v err=%v", orgs, err)
	}
	projects, err := c.Projects(context.Background(), "tok", "249796")
	if err != nil || len(projects) != 1 || projects[0].ID != "457699" || projects[0].Name != "Individual" {
		t.Fatalf("projects: %+v err=%v", projects, err)
	}
}

func TestCreateKeyFallsBackToEmptyBody(t *testing.T) {
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/projects/457699/apikey" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		var raw map[string]any
		_ = json.NewDecoder(r.Body).Decode(&raw)
		buf, _ := json.Marshal(raw)
		bodies = append(bodies, string(buf))
		if strings.Contains(string(buf), "name") {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"status":1,"message":"未知字段 name"}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":0,"result":{"apiKey":"3ae_abcdefghijklmnopqrstuvwxyz012345","apiKeyId":12,"name":"sophteam2api"}}`))
	}))
	defer srv.Close()

	key, err := NewClient(srv.URL, srv.Client()).CreateKey(context.Background(), "tok", "457699", "sophteam2api")
	if err != nil {
		t.Fatalf("CreateKey: %v", err)
	}
	if key.APIKey != "3ae_abcdefghijklmnopqrstuvwxyz012345" || key.ID != "12" {
		t.Fatalf("解析出的密钥不对: %+v", key)
	}
	if len(bodies) != 2 {
		t.Fatalf("期望两次尝试，实际 %d 次: %v", len(bodies), bodies)
	}
	if !strings.Contains(bodies[0], "name") || bodies[1] != "{}" {
		t.Fatalf("重试顺序不对: %v", bodies)
	}
}

func TestModelsCount(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/open-apis/v1/models" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer test-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"GLM-5.2"},{"id":"Qwen4-Max"},{"id":"DeepSeek-v3"}]}`))
	}))
	defer srv.Close()

	n, err := NewClient(srv.URL, srv.Client()).ModelsCount(context.Background(), srv.URL+"/api/open-apis", "test-key")
	if err != nil || n != 3 {
		t.Fatalf("ModelsCount: n=%d err=%v", n, err)
	}
}

func TestFindSecretSkipsIdentifier(t *testing.T) {
	raw := json.RawMessage(`{"apiKeyId":999,"apiKey":"stkp-0123456789abcdefghij","masked":"stkp-xxxx***yyyy"}`)
	if got := findSecret(raw); got != "stkp-0123456789abcdefghij" {
		t.Fatalf("findSecret = %q", got)
	}
}

func TestFindSecretVariants(t *testing.T) {
	cases := []struct{ raw, want string }{
		{`{"plainKey":"3ae_0123456789abcdefghijklmn"}`, "3ae_0123456789abcdefghijklmn"},
		{`{"result":{"apiKeyValue":"stkp-0123456789abcdefghij"}}`, "stkp-0123456789abcdefghij"},
		{`"3ae_0123456789abcdefghijklmn"`, "3ae_0123456789abcdefghijklmn"},
	}
	for _, c := range cases {
		if got := findSecret(json.RawMessage(c.raw)); got != c.want {
			t.Fatalf("findSecret(%s) = %q, want %q", c.raw, got, c.want)
		}
	}
}

func TestPlanKeysReveal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/orgs/53751/token-plan/keys":
			_, _ = w.Write([]byte(`{"status":0,"result":{"apiKeyId":367196,"apiKey":"stkp-mask***wyfQ","planCode":"REWARD"}}`))
		case "/api/orgs/53751/token-plan/keys/reveal":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["apiKeyId"] != float64(367196) {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"status":1,"message":"apiKeyId 类型不对"}`))
				return
			}
			_, _ = w.Write([]byte(`{"status":0,"result":{"apiKeyId":367196,"apiKey":"stkp-revealed0123456789abcdefghij","planCode":"REWARD"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	keys, err := NewClient(srv.URL, srv.Client()).PlanKeys(context.Background(), "tok", "53751")
	if err != nil || len(keys) != 1 {
		t.Fatalf("PlanKeys: %+v err=%v", keys, err)
	}
	if !keys[0].Revealed || keys[0].APIKey != "stkp-revealed0123456789abcdefghij" || keys[0].PlanCode != "REWARD" {
		t.Fatalf("reveal 结果不对: %+v", keys[0])
	}
}

func TestPlanKeysRevealForbidden(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/reveal") {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"status":46001,"code":"SUDO_REQUIRED","message":"需要二次验证"}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":0,"result":[{"apiKeyId":1,"apiKey":"stkp-mask***abcd","planCode":"REWARD"}]}`))
	}))
	defer srv.Close()

	keys, err := NewClient(srv.URL, srv.Client()).PlanKeys(context.Background(), "tok", "53751")
	if err != nil || len(keys) != 1 {
		t.Fatalf("PlanKeys: %+v err=%v", keys, err)
	}
	if keys[0].Revealed || keys[0].Error == "" {
		t.Fatalf("403 应标记未 reveal 并记录错误: %+v", keys[0])
	}
}

func TestCodeDeviceFlow(t *testing.T) {
	var approveBody map[string]any
	var approveAuth string
	var exBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/open-apis/sophcode-cli/auth/device":
			_, _ = w.Write([]byte(`{"status":0,"result":{"device_code":"dev-123","user_code":"ABCD-EFGH","expires_in":600,"interval":5}}`))
		case "/api/open-apis/sophcode-cli/auth/device/authorization/approve":
			approveAuth = r.Header.Get("Authorization")
			_ = json.NewDecoder(r.Body).Decode(&approveBody)
			_, _ = w.Write([]byte(`{"status":0,"result":true}`))
		case "/api/open-apis/sophcode-cli/auth/device/token":
			_ = json.NewDecoder(r.Body).Decode(&exBody)
			_, _ = w.Write([]byte(`{"access_token":"sat-access-0123456789","refresh_token":"sat-refresh-0123456789","expires_in":3600}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := NewClient(srv.URL, srv.Client())
	ctx := context.Background()
	dev, err := c.CodeDeviceStart(ctx)
	if err != nil || dev.DeviceCode != "dev-123" || dev.UserCode != "ABCD-EFGH" || dev.ExpiresIn != 600 {
		t.Fatalf("CodeDeviceStart: %+v err=%v", dev, err)
	}
	if err := c.CodeApprove(ctx, "sess-token", dev.UserCode); err != nil {
		t.Fatalf("CodeApprove: %v", err)
	}
	if approveAuth != "Bearer sess-token" || approveBody["userCode"] != "ABCD-EFGH" {
		t.Fatalf("approve 请求不对: auth=%q body=%v", approveAuth, approveBody)
	}
	cred, err := c.CodeExchange(ctx, dev.DeviceCode)
	if err != nil || cred.AccessToken == "" || cred.RefreshToken == "" || cred.ExpiresAt.IsZero() {
		t.Fatalf("CodeExchange: %+v err=%v", cred, err)
	}
	if exBody["deviceCode"] != "dev-123" {
		t.Fatalf("token 请求体不对: %v", exBody)
	}
}
