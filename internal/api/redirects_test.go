package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rsfree/sophteam2api/internal/modelredirect"
	"github.com/rsfree/sophteam2api/internal/reqlog"
)

// 面板「模型重定向」恢复后的契约：
//   - 管理面（/panel/api/redirects）只认 ADMIN_KEY；
//   - PUT 先做结构校验（必填/重复/链式）再做引擎目录校验（目标必须是目录里的模型名或别名）；
//   - 保存即生效：下一个 /code/v1 请求用 from 调用会被改写成 to（计价/回显/日志都按 to）；
//   - redirect 的 from 会作为虚拟模型出现在 /code/v1/models（同一 id 不重复）。
func TestRedirectsCRUD(t *testing.T) {
	s := offlineChat(t, `printf '%s\n' '{"type":"result"}'`)
	s.Redirects = modelredirect.New("")
	mux := http.NewServeMux()
	s.registerRedirects(mux, PanelAPI)

	do := func(method, body, token string) *httptest.ResponseRecorder {
		var r *http.Request
		if body != "" {
			r = httptest.NewRequest(method, PanelAPI+"/redirects", strings.NewReader(body))
		} else {
			r = httptest.NewRequest(method, PanelAPI+"/redirects", nil)
		}
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w
	}

	if w := do("GET", "", s.LocalKey); w.Code != http.StatusUnauthorized {
		t.Fatalf("LOCAL_KEY 不应访问重定向管理面: %d", w.Code)
	}
	if w := do("GET", "", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("无密钥不应访问重定向管理面: %d", w.Code)
	}
	w := do("GET", "", s.AdminKey)
	if w.Code != http.StatusOK {
		t.Fatalf("admin 读重定向: %d %s", w.Code, w.Body.String())
	}
	var got struct {
		Redirects []modelredirect.Rule `json:"redirects"`
		Count     int                  `json:"count"`
		Models    []string             `json:"models"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("解析: %v", err)
	}
	if got.Count != 0 || len(got.Models) == 0 {
		t.Fatalf("初始应为 0 条且带目录候选（来自引擎目录）: %+v", got)
	}
	for _, want := range []string{"GLM-5.3", "Auto", "Qwen4-Max"} {
		found := false
		for _, m := range got.Models {
			if m == want {
				found = true
			}
		}
		if !found {
			t.Errorf("候选目标缺少 %q：%v", want, got.Models)
		}
	}

	// 结构校验：链式（to 是另一条规则的 from）、重复 from、左右相同、缺边。
	for _, bad := range []string{
		`{"redirects":[{"from":"a","to":"GLM-5.3"},{"from":"b","to":"a"}]}`,
		`{"redirects":[{"from":"a","to":"GLM-5.3"},{"from":"a","to":"Auto"}]}`,
		`{"redirects":[{"from":"a","to":"a"}]}`,
		`{"redirects":[{"from":"a","to":""}]}`,
	} {
		if w := do("PUT", bad, s.AdminKey); w.Code != http.StatusBadRequest {
			t.Errorf("非法规则应 400: %s → %d %s", bad, w.Code, w.Body.String())
		}
	}
	// 目标校验：不在引擎目录里的模型名必须拒绝（避免规则看起来生效却永远打不通）。
	w = do("PUT", `{"redirects":[{"from":"glm-5-4","to":"GLM-5.4"}]}`, s.AdminKey)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "不在引擎模型目录内") {
		t.Fatalf("目录外目标应 400: %d %s", w.Code, w.Body.String())
	}
	// 合法写入（目标可以是显示名，也可以是引擎别名）。
	w = do("PUT", `{"redirects":[{"from":"glm-5-4","to":"GLM-5.3"},{"from":"fast","to":"qfmodel"}]}`, s.AdminKey)
	if w.Code != http.StatusOK {
		t.Fatalf("合法规则保存失败: %d %s", w.Code, w.Body.String())
	}
	var saved struct {
		Count     int                  `json:"count"`
		Redirects []modelredirect.Rule `json:"redirects"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &saved); err != nil || saved.Count != 2 {
		t.Fatalf("保存响应不对: %s", w.Body.String())
	}
	// 再读回来一致。
	w = do("GET", "", s.AdminKey)
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.Count != 2 ||
		got.Redirects[0].From != "glm-5-4" || got.Redirects[0].To != "GLM-5.3" {
		t.Fatalf("读回规则不一致: %s", w.Body.String())
	}
	// 客户端密钥不能改重定向。
	if w := do("PUT", `{"redirects":[]}`, s.AdminKey[:8]); w.Code != http.StatusUnauthorized {
		t.Fatalf("伪造密钥不应能保存重定向: %d", w.Code)
	}
}

// 未装配 Redirects 时管理接口 503，且 chat 路径不受影响。
func TestRedirectsStoreNil(t *testing.T) {
	s := &Server{AdminKey: "adm"}
	mux := http.NewServeMux()
	s.registerRedirects(mux, PanelAPI)
	r := httptest.NewRequest(http.MethodGet, PanelAPI+"/redirects", nil)
	r.Header.Set("Authorization", "Bearer adm")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("未装配 Redirects 应 503: %d %s", w.Code, w.Body.String())
	}
	if got := s.redirectModel("anything"); got != "anything" {
		t.Fatalf("未启用时 redirectModel 应原样返回: %q", got)
	}
}

// 保存即生效：客户端用 from 调 /code/v1/chat/completions，网关改写成 to（引擎目录里的
// 显示名/别名）——回显给客户端的 model、请求日志都记改写后的目标名；未命中重定向的未知
// 名字仍然 404（不编造兜底）。
func TestRedirectAppliedInChat(t *testing.T) {
	s := offlineChat(t, `printf '%s\n' '{"type":"result"}'`)
	s.Redirects = modelredirect.New("")
	if _, err := s.Redirects.Replace([]modelredirect.Rule{{From: "glm-5-4", To: "GLM-5.3"}}); err != nil {
		t.Fatal(err)
	}

	// 重定向命中：model 写 glm-5-4 → 实际用 GLM-5.3（gmodel），200 且回显 GLM-5.3。
	w := postChat(s, `{"model":"glm-5-4","messages":[{"role":"user","content":"hi"}]}`, s.AdminKey, "")
	if w.Code != 200 {
		t.Fatalf("重定向后的请求应成功: %d %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"model":"GLM-5.3"`) {
		t.Fatalf("回显应为重定向目标名: %s", w.Body.String())
	}
	last := s.ReqLog.Recent(1, reqlog.Filter{})[0]
	if last.Model != "GLM-5.3" {
		t.Fatalf("请求日志模型应为目标名 GLM-5.3，得到 %q", last.Model)
	}

	// 未命中重定向的未知模型：仍 404 not_found（不编造兜底）。
	checkChatError(t, postChat(s, `{"model":"no-such-model","messages":[{"role":"user","content":"hi"}]}`, s.AdminKey, ""), 404, "not_found")

	// 重定向可改：清空后 glm-5-4 回到未知名 404。
	if _, err := s.Redirects.Replace(nil); err != nil {
		t.Fatal(err)
	}
	checkChatError(t, postChat(s, `{"model":"glm-5-4","messages":[{"role":"user","content":"hi"}]}`, s.AdminKey, ""), 404, "not_found")
}

// /code/v1/models 把重定向的 from 作为虚拟模型条目列出，且被接管的目录条目不再重复出现。
func TestModelsListsRedirects(t *testing.T) {
	s := offlineChat(t, `printf '%s\n' '{"type":"result"}'`)
	s.Redirects = modelredirect.New("")
	if _, err := s.Redirects.Replace([]modelredirect.Rule{{From: "glm-5-4", To: "GLM-5.3"}}); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodGet, "/code/v1/models", nil)
	r.Header.Set("Authorization", "Bearer "+s.AdminKey)
	w := httptest.NewRecorder()
	s.chatModels(w, r)
	if w.Code != 200 {
		t.Fatalf("models: %d %s", w.Code, w.Body.String())
	}
	var doc struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	ids := map[string]int{}
	for _, m := range doc.Data {
		ids[m.ID]++
	}
	if ids["glm-5-4"] != 1 {
		t.Errorf("重定向名应作为虚拟模型出现一次: %v", ids)
	}
	for id, n := range ids {
		if n != 1 {
			t.Errorf("模型 %s 出现 %d 次（应去重）", id, n)
		}
	}
	for _, want := range []string{"GLM-5.3", "Auto", "Qwen3.8-Flash"} {
		if ids[want] == 0 {
			t.Errorf("目录模型 %s 不应缺失: %v", want, ids)
		}
	}
}

// /v1/* 与 /code/v1/* 是同一组处理器（同一鉴权 / 同一 Code 池）：base_url 写 host 的
// OpenAI SDK / 网关默认拼 /v1/...，不应 404。
func TestV1AliasRoutes(t *testing.T) {
	s := offlineChat(t, `printf '%s\n' '{"type":"result"}'`)
	mux := http.NewServeMux()
	RegisterChatCompat(mux, s)

	do := func(method, path, body, key string) *httptest.ResponseRecorder {
		var r *http.Request
		if body != "" {
			r = httptest.NewRequest(method, path, strings.NewReader(body))
		} else {
			r = httptest.NewRequest(method, path, nil)
		}
		if key != "" {
			r.Header.Set("Authorization", "Bearer "+key)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w
	}
	// 需要鉴权（不再 404）。
	if w := do("GET", "/v1/models", "", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("无密钥 /v1/models 应 401: %d %s", w.Code, w.Body.String())
	}
	// 带 ADMIN_KEY：模型目录正常返回。
	if w := do("GET", "/v1/models", "", s.AdminKey); w.Code != 200 || !strings.Contains(w.Body.String(), `"GLM-5.3"`) {
		t.Fatalf("/v1/models: %d %s", w.Code, w.Body.String())
	}
	// /v1/chat/completions 与 /code/v1/chat/completions 行为一致（回显模型名）。
	w := do("POST", "/v1/chat/completions", `{"model":"GLM-5.3","messages":[{"role":"user","content":"hi"}]}`, s.AdminKey)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"model":"GLM-5.3"`) {
		t.Fatalf("/v1/chat/completions: %d %s", w.Code, w.Body.String())
	}
	// /v1/policy 也可用。
	if w := do("GET", "/v1/policy", "", s.AdminKey); w.Code != 200 {
		t.Fatalf("/v1/policy: %d %s", w.Code, w.Body.String())
	}
	// 重定向在 /v1 上同样生效。
	s.Redirects = modelredirect.New("")
	if _, err := s.Redirects.Replace([]modelredirect.Rule{{From: "glm-5-4", To: "GLM-5.3"}}); err != nil {
		t.Fatal(err)
	}
	w = do("POST", "/v1/chat/completions", `{"model":"glm-5-4","messages":[{"role":"user","content":"hi"}]}`, s.AdminKey)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"model":"GLM-5.3"`) {
		t.Fatalf("/v1 重定向: %d %s", w.Code, w.Body.String())
	}
}
