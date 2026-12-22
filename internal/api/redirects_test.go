package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rsfree/sophteam2api/internal/modelredirect"
	"github.com/rsfree/sophteam2api/internal/pool"
)

func newRedirectsHarness(t *testing.T, handler http.HandlerFunc) (*Server, *http.ServeMux) {
	t.Helper()
	up := httptest.NewServer(handler)
	t.Cleanup(up.Close)
	p := pool.New(pool.DefaultConfig(), "")
	if _, err := p.Add("stkp-test", "test", nil, nil, nil); err != nil {
		t.Fatalf("pool.Add: %v", err)
	}
	s := &Server{
		AdminKey:  "adm",
		Pool:      p,
		Upstream:  up.URL,
		Client:    up.Client(),
		Redirects: modelredirect.New(""),
		Aliases:   map[string]string{"gmodel": "GLM-5.3"},
	}
	mux := http.NewServeMux()
	s.registerRedirects(mux, "/panel/api")
	return s, mux
}

func redirectsReq(mux *http.ServeMux, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer adm")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func modelListUpstream(ids ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		type item struct {
			ID string `json:"id"`
		}
		doc := struct {
			Data []item `json:"data"`
		}{}
		for _, id := range ids {
			doc.Data = append(doc.Data, item{ID: id})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(doc)
	}
}

func TestRedirectsGetListAndModels(t *testing.T) {
	_, mux := newRedirectsHarness(t, modelListUpstream("Kimi-K3", "GLM-5.2", "GLM-5.2", "DeepSeek-V4.1-Flash-1214"))

	rec := redirectsReq(mux, http.MethodGet, "/panel/api/redirects", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET: %d %s", rec.Code, rec.Body.String())
	}
	var doc struct {
		Redirects []modelredirect.Rule `json:"redirects"`
		Count     int                  `json:"count"`
		Aliases   map[string]string    `json:"aliases"`
		Models    []string             `json:"models"`
		ModelsErr string               `json:"models_error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Count != 0 || len(doc.Redirects) != 0 {
		t.Fatalf("初始应为空: %+v", doc)
	}
	if doc.Aliases["gmodel"] != "GLM-5.3" {
		t.Fatalf("旧别名未返回: %+v", doc.Aliases)
	}
	want := []string{"DeepSeek-V4.1-Flash-1214", "GLM-5.2", "Kimi-K3"} // 去重 + 大小写不敏感字典序
	if doc.ModelsErr != "" || len(doc.Models) != len(want) {
		t.Fatalf("models = %v err=%q", doc.Models, doc.ModelsErr)
	}
	for i := range want {
		if doc.Models[i] != want[i] {
			t.Fatalf("models = %v，期望 %v", doc.Models, want)
		}
	}
}

func TestRedirectsPutValidationAndHotEffect(t *testing.T) {
	s, mux := newRedirectsHarness(t, modelListUpstream("GLM-5.2", "Kimi-K3"))

	rec := redirectsReq(mux, http.MethodPut, "/panel/api/redirects",
		`{"redirects":[{"from":"glm-5-4","to":"GLM-5.2"},{"from":"kimi","to":"Kimi-K3"},{"from":"","to":""}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT: %d %s", rec.Code, rec.Body.String())
	}
	if to, ok := s.Redirects.Lookup("glm-5-4"); !ok || to != "GLM-5.2" {
		t.Fatalf("未写入 Store: %q %v", to, ok)
	}
	if s.Redirects.Len() != 2 {
		t.Fatalf("空白行应被忽略，当前 %d 条", s.Redirects.Len())
	}

	// 非法规则：400，且原规则保持不变。
	bad := []struct {
		name string
		body string
		want string
	}{
		{"缺右边", `{"redirects":[{"from":"x","to":""}]}`, "都必须填写"},
		{"重复左边", `{"redirects":[{"from":"x","to":"A"},{"from":"x","to":"B"}]}`, "重复"},
		{"链式", `{"redirects":[{"from":"x","to":"y"},{"from":"y","to":"GLM-5.2"}]}`, "最终上游 id"},
	}
	for _, c := range bad {
		t.Run(c.name, func(t *testing.T) {
			rec := redirectsReq(mux, http.MethodPut, "/panel/api/redirects", c.body)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), c.want) {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			if s.Redirects.Len() != 2 {
				t.Fatalf("失败后规则被改动: %d 条", s.Redirects.Len())
			}
		})
	}

	// GET 反映最新规则。
	rec = redirectsReq(mux, http.MethodGet, "/panel/api/redirects", "")
	var doc struct {
		Redirects []modelredirect.Rule `json:"redirects"`
		Count     int                  `json:"count"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Count != 2 || doc.Redirects[0].From != "glm-5-4" || doc.Redirects[1].From != "kimi" {
		t.Fatalf("GET 未反映最新规则: %+v", doc)
	}

	// 保存空列表 = 清空。
	rec = redirectsReq(mux, http.MethodPut, "/panel/api/redirects", `{"redirects":[]}`)
	if rec.Code != http.StatusOK || s.Redirects.Len() != 0 {
		t.Fatalf("清空失败: %d %s", rec.Code, rec.Body.String())
	}
}

func TestRedirectsTargetMustBeInAllowlist(t *testing.T) {
	s, mux := newRedirectsHarness(t, modelListUpstream("GLM-5.2", "Kimi-K3"))
	s.Allowlist = map[string]bool{"GLM-5.2": true}

	// 白名单外的目标直接拒绝
	rec := redirectsReq(mux, http.MethodPut, "/panel/api/redirects", `{"redirects":[{"from":"kimi","to":"Kimi-K3"}]}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "白名单") {
		t.Fatalf("白名单外目标应 400: %d %s", rec.Code, rec.Body.String())
	}
	if s.Redirects.Len() != 0 {
		t.Fatal("被拒绝的保存不应落规则")
	}
	// 白名单内目标正常保存
	rec = redirectsReq(mux, http.MethodPut, "/panel/api/redirects", `{"redirects":[{"from":"glm-5-4","to":"GLM-5.2"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("白名单内目标应 200: %d %s", rec.Code, rec.Body.String())
	}
	// 下拉模型列表同样按白名单过滤
	rec = redirectsReq(mux, http.MethodGet, "/panel/api/redirects", "")
	var doc struct {
		Models []string `json:"models"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Models) != 1 || doc.Models[0] != "GLM-5.2" {
		t.Fatalf("下拉列表未按白名单过滤: %v", doc.Models)
	}
}

func TestRedirectsUpstreamModelsFailureDoesNotBreakGet(t *testing.T) {
	_, mux := newRedirectsHarness(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	})
	rec := redirectsReq(mux, http.MethodGet, "/panel/api/redirects", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("上游目录失败不应拖垮 GET: %d %s", rec.Code, rec.Body.String())
	}
	var doc struct {
		Models    []string `json:"models"`
		ModelsErr string   `json:"models_error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Models) != 0 || !strings.Contains(doc.ModelsErr, "HTTP 500") {
		t.Fatalf("models_error 异常: models=%v err=%q", doc.Models, doc.ModelsErr)
	}

	// 号池空：同样 200 + 原因
	s := &Server{AdminKey: "adm", Redirects: modelredirect.New(""), Upstream: "http://example.invalid"}
	mux2 := http.NewServeMux()
	s.registerRedirects(mux2, "/panel/api")
	rec = redirectsReq(mux2, http.MethodGet, "/panel/api/redirects", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "models_error") {
		t.Fatalf("空号池应带 models_error: %d %s", rec.Code, rec.Body.String())
	}
}

func TestRedirectsAuthAndDisabled(t *testing.T) {
	s, mux := newRedirectsHarness(t, modelListUpstream("GLM-5.2"))

	// 非 admin 401
	req := httptest.NewRequest(http.MethodGet, "/panel/api/redirects", nil)
	req.Header.Set("Authorization", "Bearer wrong")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("错误密钥应 401，得到 %d", rec.Code)
	}
	// 写接口同样鉴权
	req = httptest.NewRequest(http.MethodPut, "/panel/api/redirects", strings.NewReader(`{"redirects":[]}`))
	req.Header.Set("Authorization", "Bearer wrong")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("PUT 错误密钥应 401，得到 %d", rec.Code)
	}
	// Store 未启用 503
	s.Redirects = nil
	rec = redirectsReq(mux, http.MethodGet, "/panel/api/redirects", "")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("禁用时应 503，得到 %d", rec.Code)
	}
}
