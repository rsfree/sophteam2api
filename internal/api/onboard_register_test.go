package api

import (
	"encoding/json"
	"net/http"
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
