package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rsfree/sophteam2api/internal/sessions"
	"github.com/rsfree/sophteam2api/internal/welfare"
)

type sessionHarness struct {
	srv      *Server
	upstream *httptest.Server
	mux      *http.ServeMux
	store    *sessions.Store
	hits     *int32
}

func newSessionHarness(t *testing.T) *sessionHarness {
	t.Helper()
	var hits int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		switch r.URL.Path {
		case "/api/user":
			_, _ = w.Write([]byte(`{"status":"ok","user_id":"217041","display_name":"用户5314","org_id":"srv_sophteam"}`))
		case "/api/sophteam/v1/growth/claim":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			_, _ = w.Write([]byte(`{"status":"ok","created":true,"attribution":{"kind":"` + body["kind"] +
				`","code":"` + body["code"] + `","status":"granted","grant_status":"granted","reward_yuan":30}}`))
		case "/api/sys/login/refresh":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": 0,
				"result": map[string]any{"token": "new.token.sig", "refreshToken": "rf2",
					"expires": time.Now().Add(time.Hour).Format(time.RFC3339)},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(up.Close)

	st := sessions.New("")
	s := &Server{
		AdminKey:   "test-key",
		Sessions:   st,
		TeamClient: sessions.NewClient(up.URL, up.Client()),
		Welfare:    welfare.New(welfare.Config{}, nil, ""),
	}
	mux := http.NewServeMux()
	s.Register(mux)
	return &sessionHarness{srv: s, upstream: up, mux: mux, store: st, hits: &hits}
}

func (h *sessionHarness) do(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, path, nil)
	} else {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	}
	r.Header.Set("Authorization", "Bearer test-key")
	w := httptest.NewRecorder()
	h.mux.ServeHTTP(w, r)
	return w
}

func (h *sessionHarness) seed(t *testing.T, token, refresh string) string {
	t.Helper()
	item, _, err := h.store.Import(`{"token":"`+token+`","refreshToken":"`+refresh+`"}`, "测试")
	if err != nil {
		t.Fatal(err)
	}
	return item.ID
}

const testJWT = "eyJhbGciOiJIUzI1NiJ9.eyJleHAiOjE3OTcwMDAwMDB9.sig"

func TestImportSessionProbesOnlyOnce(t *testing.T) {
	h := newSessionHarness(t)
	payload := `{"text":"{\"token\":\"` + testJWT + `\",\"refreshToken\":\"rf\"}","note":"主号"}`

	first := h.do(t, http.MethodPost, "/panel/api/sessions", payload)
	if first.Code != http.StatusOK {
		t.Fatalf("导入应成功：%d %s", first.Code, first.Body.String())
	}
	var out map[string]any
	_ = json.Unmarshal(first.Body.Bytes(), &out)
	if out["created"] != true {
		t.Fatalf("首次导入应 created=true：%v", out)
	}
	if n := atomic.LoadInt32(h.hits); n != 1 {
		t.Fatalf("首次导入应探活一次，实际上游调用 %d", n)
	}

	second := h.do(t, http.MethodPost, "/panel/api/sessions", payload)
	if second.Code != http.StatusOK {
		t.Fatalf("重复导入应成功：%d", second.Code)
	}
	_ = json.Unmarshal(second.Body.Bytes(), &out)
	if out["created"] != false {
		t.Fatalf("重复导入应 created=false：%v", out)
	}
	if n := atomic.LoadInt32(h.hits); n != 1 {
		t.Fatalf("重复导入不应产生上游调用（幂等），实际 %d", n)
	}
	if views, _ := h.store.List(); len(views) != 1 || views[0].State != sessions.StateValid {
		t.Fatalf("落库结果不对：%+v", views)
	}
}

func TestClaimRequiresConfirmAndValidCode(t *testing.T) {
	h := newSessionHarness(t)
	id := h.seed(t, testJWT, "rf")

	cases := []struct {
		name string
		body string
		want int
	}{
		{"缺 confirm", `{"session":"` + id + `","code":"0OZF0W"}`, http.StatusBadRequest},
		{"码太短", `{"session":"` + id + `","code":"ab","confirm":true}`, http.StatusBadRequest},
		{"kind 非法", `{"session":"` + id + `","code":"0OZF0W","kind":"other","confirm":true}`, http.StatusBadRequest},
		{"会话不存在", `{"session":"nope","code":"0OZF0W","confirm":true}`, http.StatusNotFound},
	}
	for _, c := range cases {
		w := h.do(t, http.MethodPost, "/panel/api/growth/claim", c.body)
		if w.Code != c.want {
			t.Fatalf("%s: 期望 %d，实际 %d（%s）", c.name, c.want, w.Code, w.Body.String())
		}
	}
	if n := atomic.LoadInt32(h.hits); n != 0 {
		t.Fatalf("参数校验必须在上游调用之前拦下，实际调用了 %d 次", n)
	}
}

func TestClaimSuccessReturnsOutcome(t *testing.T) {
	h := newSessionHarness(t)
	id := h.seed(t, testJWT, "rf")
	w := h.do(t, http.MethodPost, "/panel/api/growth/claim",
		`{"session":"`+id+`","code":"0OZF0W","confirm":true}`)
	if w.Code != http.StatusOK {
		t.Fatalf("领取应成功：%d %s", w.Code, w.Body.String())
	}
	var out struct {
		OK      bool              `json:"ok"`
		Kind    string            `json:"kind"`
		Outcome map[string]string `json:"outcome"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	if !out.OK || out.Kind != "invite" || out.Outcome["status"] != "granted" || out.Outcome["reward_yuan"] != "30" {
		t.Fatalf("领取结论不对：%+v", out)
	}
}

func TestRefreshRejectsWelfareOwnedSession(t *testing.T) {
	h := newSessionHarness(t)
	id := h.seed(t, testJWT, "rf")
	h.srv.Welfare.Client().SetTokens(testJWT, "welfare-rf", time.Time{})

	w := h.do(t, http.MethodPost, "/panel/api/sessions/"+id+"/refresh", "")
	if w.Code != http.StatusConflict {
		t.Fatalf("共用会话应拒绝刷新（409），实际 %d %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "福利中心") {
		t.Fatalf("拒绝原因应指明福利中心：%s", w.Body.String())
	}
	if n := atomic.LoadInt32(h.hits); n != 0 {
		t.Fatalf("被拒绝的刷新不应打到上游，实际 %d", n)
	}
}

func TestRefreshWithoutRefreshToken(t *testing.T) {
	h := newSessionHarness(t)
	item, _, _ := h.store.Import(testJWT, "")
	w := h.do(t, http.MethodPost, "/panel/api/sessions/"+item.ID+"/refresh", "")
	if w.Code != http.StatusConflict {
		t.Fatalf("无 refresh token 应 409，实际 %d", w.Code)
	}
}

func TestRefreshRotatesStore(t *testing.T) {
	h := newSessionHarness(t)
	id := h.seed(t, testJWT, "rf")
	w := h.do(t, http.MethodPost, "/panel/api/sessions/"+id+"/refresh", "")
	if w.Code != http.StatusOK {
		t.Fatalf("刷新应成功：%d %s", w.Code, w.Body.String())
	}
	tok, rf, _ := h.store.Tokens(id)
	if tok != "new.token.sig" || rf != "rf2" {
		t.Fatalf("轮换后凭证未写回：tok=%q rf=%q", tok, rf)
	}
}

func TestRemoveSession(t *testing.T) {
	h := newSessionHarness(t)
	id := h.seed(t, testJWT, "rf")
	if w := h.do(t, http.MethodDelete, "/panel/api/sessions/"+id, ""); w.Code != http.StatusOK {
		t.Fatalf("删除应成功：%d", w.Code)
	}
	if views, _ := h.store.List(); len(views) != 0 {
		t.Fatalf("删除后应为空：%+v", views)
	}
	if w := h.do(t, http.MethodDelete, "/panel/api/sessions/"+id, ""); w.Code != http.StatusNotFound {
		t.Fatalf("重复删除应 404，实际 %d", w.Code)
	}
}

func TestSessionEndpointsRequireAdminKey(t *testing.T) {
	h := newSessionHarness(t)
	r := httptest.NewRequest(http.MethodGet, "/panel/api/sessions", nil)
	w := httptest.NewRecorder()
	h.mux.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("无密钥应 401，实际 %d", w.Code)
	}
}

// 旧前缀 /admin 是隧道内别名，必须与新前缀行为一致，避免既有脚本静默 404。
func TestAdminAliasStillServes(t *testing.T) {
	h := newSessionHarness(t)
	if w := h.do(t, http.MethodGet, "/admin/sessions", ""); w.Code != http.StatusOK {
		t.Fatalf("别名 /admin/sessions 应 200，实际 %d", w.Code)
	}
	// 页面：/panel/ 与 /admin 都要吐出同一份 HTML。
	// 特征串用「引用了面板主脚本」+「会话视图存在」：面板已从单文件 page-* 布局
	// 迁到 workbuddy2api 同构的 view-* 布局，page-sessions 这个 id 不再存在。
	for _, p := range []string{"/panel/", "/admin"} {
		r := httptest.NewRequest(http.MethodGet, p, nil)
		rec := httptest.NewRecorder()
		h.mux.ServeHTTP(rec, r)
		body := rec.Body.String()
		if rec.Code != http.StatusOK || !strings.Contains(body, "/panel/app.js") || !strings.Contains(body, `id="view-sessions"`) {
			t.Fatalf("%s 应返回面板 HTML，实际 %d", p, rec.Code)
		}
	}
	// 未命中的接口必须是 JSON 404，不能回落到页面 HTML
	r := httptest.NewRequest(http.MethodGet, "/panel/api/nope", nil)
	rec := httptest.NewRecorder()
	h.mux.ServeHTTP(rec, r)
	if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "<html") {
		t.Fatalf("未知接口应 JSON 404，实际 %d %s", rec.Code, rec.Body.String())
	}
}
