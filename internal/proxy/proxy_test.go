package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rsfree/sophteam2api/internal/modelredirect"
	"github.com/rsfree/sophteam2api/internal/pool"
)

// 假上游：先发一帧，停一会儿，再发剩余并结束。
// 用来暴露「roundTrip 提前 cancel 导致流被截断」这类问题——
// 响应小、一次性落在 TCP 缓冲里时是看不出来的。
func slowStreamUpstream(t *testing.T, head, tail string, gap time.Duration) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		f, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, head)
		if f != nil {
			f.Flush()
		}
		time.Sleep(gap)
		_, _ = io.WriteString(w, tail)
		if f != nil {
			f.Flush()
		}
	}))
}

func newProxyForTest(t *testing.T, upstream string) *Handler {
	t.Helper()
	p := pool.New(pool.Config{}, "")
	if _, err := p.Add("stkp-test", "test", nil, nil, nil); err != nil {
		t.Fatalf("pool.Add: %v", err)
	}
	return New(p, upstream, "", nil, 1, 5*time.Second)
}

// 流式响应必须完整转发：中途的停顿不能把 body 读断。
// 回归自 roundTrip 里 `defer cancel()` 在返回瞬间取消 context 的缺陷。
func TestStreamingSurvivesPause(t *testing.T) {
	head := "data: {\"n\":1}\n\n"
	tail := "data: {\"n\":2}\n\ndata: [DONE]\n\n"
	up := slowStreamUpstream(t, head, tail, 150*time.Millisecond)
	defer up.Close()

	h := newProxyForTest(t, up.URL)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"m","stream":true}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeV1(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, head) {
		t.Fatalf("首帧丢失: %q", body)
	}
	if !strings.Contains(body, tail) {
		t.Fatalf("尾部被截断（context 被提前取消）: %q", body)
	}
}

// 非流式在小响应下本来就正常，这里锁定「不能被误伤」。
func TestNonStreamStillWorks(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}]}`)
	}))
	defer up.Close()

	h := newProxyForTest(t, up.URL)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"m"}`))
	rec := httptest.NewRecorder()
	h.ServeV1(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"ok"`) {
		t.Fatalf("body = %q", rec.Body.String())
	}
}

// 多块大流（超过单次 8KB 读缓冲）也要完整。
func TestStreamingLargeBody(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 400; i++ {
		fmt.Fprintf(&b, "data: {\"i\":%d}\n\n", i)
	}
	payload := b.String() + "data: [DONE]\n\n"
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		f, _ := w.(http.Flusher)
		// 分两段发，中间停顿，确保跨越读缓冲边界
		half := len(payload) / 2
		_, _ = io.WriteString(w, payload[:half])
		if f != nil {
			f.Flush()
		}
		time.Sleep(80 * time.Millisecond)
		_, _ = io.WriteString(w, payload[half:])
		if f != nil {
			f.Flush()
		}
	}))
	defer up.Close()

	h := newProxyForTest(t, up.URL)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"m","stream":true}`))
	rec := httptest.NewRecorder()
	h.ServeV1(rec, req)

	got := rec.Body.String()
	if len(got) != len(payload) {
		t.Fatalf("字节数 = %d，期望 %d（被截断）", len(got), len(payload))
	}
	if !strings.Contains(got, "data: [DONE]") {
		t.Fatal("缺少 [DONE]")
	}
}

// ── 别名 ────────────────────────────────

func TestParseAliases(t *testing.T) {
	got := ParseAliases(" gmodel=GLM-5.3 , fast=GLM-5.2 ,,broken,=x,y= ")
	want := map[string]string{"gmodel": "GLM-5.3", "fast": "GLM-5.2"}
	if len(got) != len(want) {
		t.Fatalf("解析结果 = %v，期望 %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("%s = %q，期望 %q", k, got[k], v)
		}
	}
}

func TestRewriteModel(t *testing.T) {
	aliases := map[string]string{"gmodel": "GLM-5.3"}
	cases := []struct {
		name      string
		body      string
		wantModel string
		wantBody  string // 空表示「原样返回」
	}{
		{"别名替换", `{"model":"gmodel","stream":true}`, "GLM-5.3", `{"model":"GLM-5.3","stream":true}`},
		{"非别名不动", `{"model":"GLM-5.2"}`, "GLM-5.2", ""},
		{"无 model 字段", `{"stream":true}`, "", ""},
		{"坏 JSON 不破坏", `not json`, "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			body, model := rewriteModel([]byte(c.body), aliases)
			if model != c.wantModel {
				t.Fatalf("model = %q，期望 %q", model, c.wantModel)
			}
			if c.wantBody != "" && string(body) != c.wantBody {
				t.Fatalf("body = %s，期望 %s", body, c.wantBody)
			}
			if c.wantBody == "" && string(body) != c.body {
				t.Fatalf("应原样返回，实际 %s", body)
			}
		})
	}
	// 无别名配置时完全不碰请求体
	body, model := rewriteModel([]byte(`{"model":"gmodel"}`), nil)
	if string(body) != `{"model":"gmodel"}` || model != "gmodel" {
		t.Fatalf("无别名时不应改写: %s / %s", body, model)
	}
}

// /v1/models 必须逐条标注实测状态，并追加别名条目。
func TestServeModelsAnnotatesStatusAndAliases(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":"GLM-5.2","object":"model"},{"id":"Kimi-K3","object":"model"}]}`)
	}))
	defer up.Close()

	h := newProxyForTest(t, up.URL)
	// GLM-5.2 标记成功过；Kimi-K3 标记被 403 屏蔽
	accts := h.Pool.All()
	accts[0].ModelOK["GLM-5.2"] = time.Now()
	accts[0].ModelBlocked["Kimi-K3"] = time.Now().Add(time.Hour)
	h.Aliases = map[string]string{"fast": "GLM-5.2"}

	rec := httptest.NewRecorder()
	h.ServeModels(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var doc struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("解析: %v", err)
	}
	byID := map[string]map[string]any{}
	for _, m := range doc.Data {
		byID[m["id"].(string)] = m
	}
	if byID["GLM-5.2"]["_status"] != "available" {
		t.Fatalf("GLM-5.2 状态 = %v", byID["GLM-5.2"]["_status"])
	}
	if byID["Kimi-K3"]["_status"] != "blocked" {
		t.Fatalf("Kimi-K3 状态 = %v", byID["Kimi-K3"]["_status"])
	}
	al, ok := byID["fast"]
	if !ok {
		t.Fatal("别名未出现在模型列表里")
	}
	if al["_alias_of"] != "GLM-5.2" || al["_status"] != "available" {
		t.Fatalf("别名条目异常: %v", al)
	}
}

// ── 响应缓存 ────────────────────────────

func TestCacheHitAndMiss(t *testing.T) {
	var upstreamCalls int
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}]}`)
	}))
	defer up.Close()

	h := newProxyForTest(t, up.URL)
	h.Cache = NewCache(time.Minute, 10)

	body := `{"model":"m","messages":[{"role":"user","content":"hi"}]}`
	// 第一次：miss，打上游
	rec1 := httptest.NewRecorder()
	h.ServeV1(rec1, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)))
	if rec1.Code != 200 || upstreamCalls != 1 {
		t.Fatalf("首次请求 code=%d calls=%d", rec1.Code, upstreamCalls)
	}
	if rec1.Header().Get("x-sophteam-cache") != "miss" {
		t.Fatalf("首次应标 miss，实际 %q", rec1.Header().Get("x-sophteam-cache"))
	}
	// 第二次：hit，不打上游
	rec2 := httptest.NewRecorder()
	h.ServeV1(rec2, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)))
	if rec2.Header().Get("x-sophteam-cache") != "hit" {
		t.Fatalf("第二次应标 hit，实际 %q", rec2.Header().Get("x-sophteam-cache"))
	}
	if upstreamCalls != 1 {
		t.Fatalf("命中后不应再打上游，实际 calls=%d", upstreamCalls)
	}
	if rec2.Body.String() != rec1.Body.String() {
		t.Fatal("命中响应体应与首次一致")
	}
}

// 流式请求不能被缓存：客户端期待增量到达。
func TestCacheSkipsStream(t *testing.T) {
	var calls int
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer up.Close()

	h := newProxyForTest(t, up.URL)
	h.Cache = NewCache(time.Minute, 10)
	body := `{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	for i := 0; i < 2; i++ {
		h.ServeV1(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)))
	}
	if calls != 2 {
		t.Fatalf("流式请求不应命中缓存，上游调用 %d 次（期望 2）", calls)
	}
}

// TTL=0 即关闭：默认不改变行为。
func TestCacheDisabledByDefault(t *testing.T) {
	var calls int
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{}`)
	}))
	defer up.Close()
	h := newProxyForTest(t, up.URL)
	h.Cache = NewCache(0, 10)
	body := `{"model":"m","messages":[]}`
	for i := 0; i < 2; i++ {
		h.ServeV1(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)))
	}
	if calls != 2 {
		t.Fatalf("TTL=0 应完全不缓存，上游调用 %d 次", calls)
	}
}

// ── 模型重定向（面板热更新） ──────────────

// 重定向立即改写转发给上游的 model；同名时覆盖静态别名，未同名的旧别名仍生效。
func TestRedirectRewritesAndOverridesAliases(t *testing.T) {
	var gotModels []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		gotModels = append(gotModels, parseModel(body))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}]}`)
	}))
	defer up.Close()

	h := newProxyForTest(t, up.URL)
	h.Aliases = map[string]string{"fast": "GLM-5.2", "gmodel": "GLM-5.3"}
	rd := modelredirect.New("")
	if _, err := rd.Replace([]modelredirect.Rule{
		{From: "fast", To: "Qwen4-Max"},  // 覆盖旧别名
		{From: "glm-5-4", To: "GLM-5.4"}, // 新增重定向
	}); err != nil {
		t.Fatal(err)
	}
	h.Redirects = rd

	for _, model := range []string{"fast", "glm-5-4", "gmodel", "GLM-5.2"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
			strings.NewReader(`{"model":"`+model+`"}`))
		h.ServeV1(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d, body=%s", model, rec.Code, rec.Body.String())
		}
	}
	want := []string{"Qwen4-Max", "GLM-5.4", "GLM-5.3", "GLM-5.2"}
	if len(gotModels) != len(want) {
		t.Fatalf("上游收到 %v，期望 %v", gotModels, want)
	}
	for i := range want {
		if gotModels[i] != want[i] {
			t.Fatalf("第 %d 个上游 model = %q，期望 %q（全部 %v）", i+1, gotModels[i], want[i], gotModels)
		}
	}

	// 热更新：保存后下一个请求立即生效（不需要重建 Handler）。
	if _, err := rd.Replace([]modelredirect.Rule{{From: "glm-5-4", To: "GLM-5.3"}}); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	h.ServeV1(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"glm-5-4"}`)))
	if got := gotModels[len(gotModels)-1]; got != "GLM-5.3" {
		t.Fatalf("热更新后上游 model = %q，期望 GLM-5.3", got)
	}
}

// /v1/models 必须包含面板重定向名，且被接管的上游 id 不能重复出现。
func TestServeModelsIncludesRedirectsWithoutDuplicates(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":"GLM-5.2","object":"model"},{"id":"Kimi-K3","object":"model"},{"id":"Qwen4-Max","object":"model"}]}`)
	}))
	defer up.Close()

	h := newProxyForTest(t, up.URL)
	h.Aliases = map[string]string{"fast": "GLM-5.2"}
	rd := modelredirect.New("")
	if _, err := rd.Replace([]modelredirect.Rule{
		{From: "fast", To: "Qwen4-Max"},  // 覆盖旧别名
		{From: "Kimi-K3", To: "GLM-5.2"}, // 与真实模型同名：虚拟条目接管，不重复
	}); err != nil {
		t.Fatal(err)
	}
	h.Redirects = rd
	h.Pool.All()[0].ModelOK["Qwen4-Max"] = time.Now()

	rec := httptest.NewRecorder()
	h.ServeModels(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var doc struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	count := map[string]int{}
	byID := map[string]map[string]any{}
	for _, m := range doc.Data {
		id, _ := m["id"].(string)
		count[id]++
		byID[id] = m
	}
	for id, n := range count {
		if n != 1 {
			t.Fatalf("/v1/models 中 id %q 出现 %d 次（应唯一）", id, n)
		}
	}
	if byID["GLM-5.2"] == nil || byID["Qwen4-Max"] == nil {
		t.Fatalf("真实模型缺失: %v", count)
	}
	if m := byID["fast"]; m == nil || m["_alias_of"] != "Qwen4-Max" {
		t.Fatalf("fast 重定向条目异常: %v", m)
	}
	if m := byID["Kimi-K3"]; m == nil || m["_alias_of"] != "GLM-5.2" || m["owned_by"] != "sophteam" {
		t.Fatalf("Kimi-K3 应由重定向虚拟条目接管: %v", m)
	}
	// 旧别名 gmodel 不在本测试配置里；这里验证重定向目标状态随目标计算。
	if m := byID["fast"]; m["_status"] != "available" {
		t.Fatalf("fast 的 _status = %v，期望 available", m["_status"])
	}
}

func TestParseUsageCachedTokens(t *testing.T) {
	cases := []struct {
		name string
		body string
		want int64
	}{
		{"openai prompt_tokens_details", `{"usage":{"prompt_tokens":100,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":80}}}`, 80},
		{"anthropic cache_read", `{"usage":{"input_tokens":100,"output_tokens":5,"cache_read_input_tokens":60}}`, 60},
		{"cached clamped to prompt", `{"usage":{"prompt_tokens":30,"prompt_tokens_details":{"cached_tokens":90}}}`, 30},
		{"none", `{"usage":{"prompt_tokens":100,"completion_tokens":5}}`, 0},
	}
	for _, tc := range cases {
		if got := parseUsage([]byte(tc.body)).CachedTokens; got != tc.want {
			t.Errorf("%s: cached = %d, want %d", tc.name, got, tc.want)
		}
	}
}
