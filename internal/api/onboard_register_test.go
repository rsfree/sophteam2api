package api

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
)

// 全新手机号：验证码登录即注册，但账号下没有组织/项目 —— 应该自动建出来再继续。
func TestOnboardRegistersNewAccount(t *testing.T) {
	var orgCreated, projCreated bool
	var orgBody, projBody map[string]any

	h := newOnboardHarness(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/sys/login/code":
			_, _ = w.Write([]byte(`{"status":0,"result":{"token":"eyJhbGciOiJIUzI1NiJ9.session.token","refreshToken":"rf-0123456789abcdef"}}`))
		case r.URL.Path == "/api/sys/user/me":
			_, _ = w.Write([]byte(`{"status":0,"result":{"name":"新用户","phoneNumber":"13900000001"}}`))
		case r.URL.Path == "/api/orgs/joined-org":
			if !orgCreated {
				_, _ = w.Write([]byte(`{"status":0,"result":[]}`))
				return
			}
			_, _ = w.Write([]byte(`{"status":0,"result":[{"id":9001,"name":"sophteam-0001","orgType":"individual","isSpecificOrg":true}]}`))
		case r.URL.Path == "/api/orgs" && r.Method == http.MethodPost:
			_ = json.NewDecoder(r.Body).Decode(&orgBody)
			orgCreated = true
			_, _ = w.Write([]byte(`{"status":0,"result":true}`))
		case r.URL.Path == "/api/orgs/9001/projects" && r.Method == http.MethodGet:
			if !projCreated {
				_, _ = w.Write([]byte(`{"status":0,"result":{"content":[]}}`))
				return
			}
			_, _ = w.Write([]byte(`{"status":0,"result":{"content":[{"id":7001,"name":"sophteam-project"}]}}`))
		case r.URL.Path == "/api/orgs/9001/projects" && r.Method == http.MethodPost:
			_ = json.NewDecoder(r.Body).Decode(&projBody)
			projCreated = true
			_, _ = w.Write([]byte(`{"status":0,"result":true}`))
		case r.URL.Path == "/api/projects/7001/apikey":
			_, _ = w.Write([]byte(`{"status":0,"result":{"apiKey":"sk-newaccount0123456789abcdef","apiKeyId":77}}`))
		case r.URL.Path == "/api/open-apis/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"a"},{"id":"b"},{"id":"c"}]}`))
		default:
			http.NotFound(w, r)
		}
	})

	rec := h.post(t, `{"phone":"13900000001","code":"999999","label":"new-01"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		OK             bool `json:"ok"`
		OrgCreated     bool `json:"org_created"`
		ProjectCreated bool `json:"project_created"`
		Org            struct {
			ID string `json:"id"`
		} `json:"org"`
		Project struct {
			ID string `json:"id"`
		} `json:"project"`
		Key struct {
			APIKey string `json:"api_key"`
		} `json:"key"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if !out.OK || !out.OrgCreated || !out.ProjectCreated {
		t.Fatalf("注册分支未生效: %s", rec.Body.String())
	}
	if out.Org.ID != "9001" || out.Project.ID != "7001" || out.Key.APIKey == "" {
		t.Fatalf("后续步骤不对: %+v", out)
	}
	if orgBody["name"] == "" || orgBody["unifiedCode"] != "13900000001" || orgBody["nickname"] == "" {
		t.Fatalf("建组织请求体不对（name/unifiedCode/nickname 都必填）: %v", orgBody)
	}
	if projBody["name"] == "" {
		t.Fatalf("建项目请求体不对: %v", projBody)
	}
	if !strings.Contains(rec.Body.String(), `"account"`) {
		t.Fatalf("应已入池: %s", rec.Body.String())
	}
}

// 上游拒绝建组织（400）时，错误体必须带上游原始 message，方便面板定位。
func TestOnboardOrgCreateRejected(t *testing.T) {
	h := newOnboardHarness(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/sys/login/code":
			_, _ = w.Write([]byte(`{"status":0,"result":{"token":"eyJhbGciOiJIUzI1NiJ9.session.token"}}`))
		case r.URL.Path == "/api/orgs/joined-org":
			_, _ = w.Write([]byte(`{"status":0,"result":[]}`))
		case r.URL.Path == "/api/orgs" && r.Method == http.MethodPost:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"status":1,"message":"组织名称长度需在 2-20 个字符之间","request_id":"rid-400-org"}`))
		default:
			http.NotFound(w, r)
		}
	})
	rec := h.post(t, `{"phone":"13900000002","code":"111111"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{`"stage":"org"`, `"upstream":400`, "组织名称长度需在", `"raw"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("错误体缺少 %s: %s", want, body)
		}
	}
}

// 注册后自动兑换 Sophteam 联系人邀请（赠送 30 的入口）。
func TestOnboardRedeemsContactInvite(t *testing.T) {
	base := okPlatform(t)
	var hit bool
	var gotAuth, gotBody string
	h := newOnboardHarness(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/sophteam/v1/contact-invites/redeem" {
			hit = true
			gotAuth = r.Header.Get("Authorization")
			b := make([]byte, 512)
			n, _ := r.Body.Read(b)
			gotBody = string(b[:n])
			_, _ = w.Write([]byte(`{"status":"ok","outcome":"connected","member_id":"225472"}`))
			return
		}
		base(w, r)
	})
	h.srv.InviteToken = "inv-tok-12345678"
	h.srv.SophteamBase = h.upstream.URL

	rec := h.post(t, `{"phone":"13800000000","code":"123456"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !hit {
		t.Fatalf("未调用兑换接口: %s", rec.Body.String())
	}
	if gotAuth != "Bearer eyJhbGciOiJIUzI1NiJ9.session.token" || !strings.Contains(gotBody, `"token":"inv-tok-12345678"`) {
		t.Fatalf("兑换请求不对: auth=%q body=%q", gotAuth, gotBody)
	}
	if !strings.Contains(rec.Body.String(), `"outcome":"connected"`) {
		t.Fatalf("结果缺 invite.outcome: %s", rec.Body.String())
	}
}

// 注册后设置登录密码：自动生成 12 位、返回 login、落盘 0600、请求只带 newPassword。
func TestOnboardSetsLoginPassword(t *testing.T) {
	base := okPlatform(t)
	var gotBody string
	var hit bool
	h := newOnboardHarness(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/sys/user/me/password" && r.Method == http.MethodPost {
			hit = true
			b := make([]byte, 512)
			n, _ := r.Body.Read(b)
			gotBody = string(b[:n])
			if r.Header.Get("Authorization") != "Bearer eyJhbGciOiJIUzI1NiJ9.session.token" {
				t.Errorf("设置密码缺少会话: %q", r.Header.Get("Authorization"))
			}
			_, _ = w.Write([]byte(`{"status":0,"result":true}`))
			return
		}
		base(w, r)
	})
	loginFile := t.TempDir() + "/accounts-login.json"
	h.srv.SophteamBase = h.upstream.URL
	h.srv.LoginFile = loginFile

	rec := h.post(t, `{"phone":"13900000001","code":"123456"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !hit {
		t.Fatalf("未调用设置密码: %s", rec.Body.String())
	}
	if strings.Contains(gotBody, "oldPassword") || !strings.Contains(gotBody, `"newPassword"`) {
		t.Fatalf("新账号设置密码请求体不对: %s", gotBody)
	}
	var out struct {
		PasswordSet bool `json:"password_set"`
		Login       struct {
			Account   string `json:"account"`
			Password  string `json:"password"`
			Generated bool   `json:"generated"`
		} `json:"login"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if !out.PasswordSet || out.Login.Account != "13900000001" || !out.Login.Generated || !validLoginPassword(out.Login.Password) {
		t.Fatalf("login 结果不对: %s", rec.Body.String())
	}
	buf, err := os.ReadFile(loginFile)
	if err != nil {
		t.Fatalf("登录凭据文件未写入: %v", err)
	}
	if !strings.Contains(string(buf), out.Login.Password) || !strings.Contains(string(buf), "13900000001") {
		t.Fatalf("凭据文件内容不对: %s", buf)
	}
	// 自定义密码合法性校验
	rec = h.post(t, `{"phone":"13900000001","code":"123456","password":"short1"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("弱密码应 400，得到 %d %s", rec.Code, rec.Body.String())
	}
}
