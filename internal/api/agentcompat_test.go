package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rsfree/sophteam2api/internal/agent"
	"github.com/rsfree/sophteam2api/internal/reqlog"
)

// fakeAgentTeam 是 /agent/v1 测试用的最小 SophTeam 团队域替身。
type fakeAgentTeam struct {
	mu      sync.Mutex
	model   string
	reply   string
	lastMsg string
	version int
}

func (f *fakeAgentTeam) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/digital-employee/models", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "items": []map[string]any{
			{"id": "model-glm-5-3", "display_name": "GLM-5.3", "label": "GLM-5.3", "kind": "named", "available": true, "price_factor": 1.6},
			{"id": "model-cmodel", "display_name": "巅峰", "label": "巅峰", "kind": "named", "available": true, "price_factor": 8},
		}})
	})
	mux.HandleFunc("GET /api/digital-employee/home/directory", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "items": []map[string]any{
			{"member_kind": "agent", "member_id": "agt-1", "display_name": "GLM"},
			{"member_kind": "human", "member_id": "62231", "display_name": "我"},
		}})
	})
	mux.HandleFunc("GET /api/digital-employee/agents/{id}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		model, ver := f.model, f.version
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "ok",
			"agent":  map[string]any{"agent_id": "agt-1", "name": "GLM", "model": model, "config_version": ver},
			"channels": []map[string]any{
				{"ch_id": "ch-team", "kind": "channel"},
				{"ch_id": "ch-dm", "kind": "direct"},
			},
		})
	})
	mux.HandleFunc("PATCH /api/digital-employee/servers/{srv}/agents/{id}/profile", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			DefaultModel string `json:"default_model"`
			Version      int    `json:"version"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.model = body.DefaultModel
		f.version++
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "model": f.model, "version": f.version})
	})
	mux.HandleFunc("POST /api/digital-employee/messages/send", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ChID string `json:"ch_id"`
			Text string `json:"text"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.lastMsg = body.Text
		f.reply = "re:" + body.Text
		f.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "ok", "message_id": "msg-u", "ch_id": body.ChID,
			"turn": map[string]any{"id": "run-1", "status": "queued"},
		})
	})
	mux.HandleFunc("GET /api/sophteam/v1/runs/{id}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		reply := f.reply
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "done", "run_id": "run-1",
			"output": map[string]any{"message_id": "msg-r", "reply": reply},
		})
		_ = reply
	})
	mux.HandleFunc("GET /api/digital-employee/channels/{ch}/messages", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		reply := f.reply
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "items": []map[string]any{
			{"message_id": "msg-u", "seq": 1, "kind": "text", "text": "q", "sender": map[string]any{"member_kind": "human"}},
			{"message_id": "msg-r", "seq": 2, "kind": "text", "text": reply, "sender": map[string]any{"member_kind": "agent", "display_name": "GLM"}},
		}})
	})
	return mux
}

func newAgentTestServer(t *testing.T) (*Server, *fakeAgentTeam) {
	t.Helper()
	f := &fakeAgentTeam{model: "model-glm-5-3", version: 1}
	ts := httptest.NewServer(f.handler())
	t.Cleanup(ts.Close)
	pool := agent.NewPool(filepath.Join(t.TempDir(), "agent-accounts.json"), agent.Config{TeamBase: ts.URL, PlatformBase: ts.URL})
	ctx := context.Background()
	if _, err := pool.AddAccount(ctx, "acct-496", "access-1", "refresh-1", time.Now().Add(2*time.Hour)); err != nil {
		t.Fatalf("AddAccount: %v", err)
	}
	s := &Server{AdminKey: "adm", Agent: pool, ReqLog: reqlog.New(100), AgentTimeout: 20 * time.Second}
	return s, f
}

func doAgentReq(t *testing.T, h http.Handler, method, path, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func TestAgentModelsAndChat(t *testing.T) {
	s, _ := newAgentTestServer(t)
	mux := http.NewServeMux()
	RegisterAgentCompat(mux, s)

	// 鉴权与 /code/v1 同口径：无 key 401。
	if rr := doAgentReq(t, mux, "GET", "/agent/v1/models", "", ""); rr.Code != http.StatusUnauthorized {
		t.Fatalf("无鉴权应 401，得到 %d", rr.Code)
	}
	rr := doAgentReq(t, mux, "GET", "/agent/v1/models", "adm", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("models 应 200，得到 %d: %s", rr.Code, rr.Body.String())
	}
	var ml struct {
		Object string `json:"object"`
		Data   []struct {
			ID      string `json:"id"`
			Object  string `json:"object"`
			OwnedBy string `json:"owned_by"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &ml); err != nil {
		t.Fatal(err)
	}
	if ml.Object != "list" || len(ml.Data) != 2 || ml.Data[0].ID != "GLM-5.3" || ml.Data[1].ID != "巅峰" {
		t.Fatalf("models 响应异常: %+v", ml)
	}
	if ml.Data[0].OwnedBy != "sophteam-agent" {
		t.Errorf("owned_by=%q", ml.Data[0].OwnedBy)
	}

	// 非流式 chat。
	body := `{"model":"GLM-5.3","messages":[{"role":"user","content":"你好"}]}`
	rr = doAgentReq(t, mux, "POST", "/agent/v1/chat/completions", "adm", body)
	if rr.Code != http.StatusOK {
		t.Fatalf("chat 应 200，得到 %d: %s", rr.Code, rr.Body.String())
	}
	var cr struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Model   string `json:"model"`
		Choices []struct {
			Message      struct{ Role, Content string } `json:"message"`
			FinishReason string                         `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
			TotalTokens      int `json:"total_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &cr); err != nil {
		t.Fatal(err)
	}
	if cr.Object != "chat.completion" || cr.Model != "GLM-5.3" || len(cr.Choices) != 1 ||
		cr.Choices[0].Message.Content != "re:你好" || cr.Choices[0].FinishReason != "stop" {
		t.Fatalf("chat 响应异常: %s", rr.Body.String())
	}
	if cr.Usage.PromptTokens <= 0 || cr.Usage.CompletionTokens <= 0 || cr.Usage.TotalTokens != cr.Usage.PromptTokens+cr.Usage.CompletionTokens {
		t.Errorf("usage 异常: %+v", cr.Usage)
	}
	// 请求日志：channel=agent，带账号标签与模型。
	entries := s.ReqLog.Recent(10, reqlog.Filter{})
	if len(entries) != 1 || entries[0].Channel != reqlog.ChannelAgent || entries[0].AccountLabel != "acct-496" || entries[0].Model != "GLM-5.3" || entries[0].Status != 200 {
		t.Fatalf("请求日志异常: %+v", entries)
	}

	// 流式：SSE 帧（role → content → finish → [DONE]）。
	bodyStream := `{"model":"GLM-5.3","messages":[{"role":"user","content":"流式"}],"stream":true}`
	rr = doAgentReq(t, mux, "POST", "/agent/v1/chat/completions", "adm", bodyStream)
	if rr.Code != http.StatusOK || !strings.HasPrefix(rr.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("stream 应 200 SSE，得到 %d %q", rr.Code, rr.Header().Get("Content-Type"))
	}
	out := rr.Body.String()
	for _, want := range []string{"chat.completion.chunk", `"role":"assistant"`, "re:流式", `"finish_reason":"stop"`, "data: [DONE]"} {
		if !strings.Contains(out, want) {
			t.Errorf("SSE 缺少 %q:\n%s", want, out)
		}
	}

	// 未知模型 404；空 messages 400；max_tokens 截断 finish_reason=length。
	if rr := doAgentReq(t, mux, "POST", "/agent/v1/chat/completions", "adm", `{"model":"gpt-4o","messages":[{"role":"user","content":"x"}]}`); rr.Code != http.StatusNotFound {
		t.Errorf("未知模型应 404，得到 %d: %s", rr.Code, rr.Body.String())
	}
	if rr := doAgentReq(t, mux, "POST", "/agent/v1/chat/completions", "adm", `{"model":"GLM-5.3","messages":[]}`); rr.Code != http.StatusBadRequest {
		t.Errorf("空 messages 应 400，得到 %d", rr.Code)
	}
	rr = doAgentReq(t, mux, "POST", "/agent/v1/chat/completions", "adm", `{"model":"GLM-5.3","messages":[{"role":"user","content":"你好世界"}],"max_tokens":1}`)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"finish_reason":"length"`) {
		t.Errorf("max_tokens 截断应 finish_reason=length: %d %s", rr.Code, rr.Body.String())
	}

	// 多轮 messages 折成带角色标记的提示词后照常返回。
	multi := `{"model":"GLM-5.3","messages":[{"role":"system","content":"你是翻译"},{"role":"user","content":"hello"},{"role":"assistant","content":"你好"},{"role":"user","content":"world"}]}`
	rr = doAgentReq(t, mux, "POST", "/agent/v1/chat/completions", "adm", multi)
	if rr.Code != http.StatusOK {
		t.Fatalf("多轮 chat 应 200: %d %s", rr.Code, rr.Body.String())
	}
}

func TestAgentPanelAccounts(t *testing.T) {
	s, _ := newAgentTestServer(t)
	mux := http.NewServeMux()
	s.registerAgent(mux, "/panel/api")

	rr := doAgentReq(t, mux, "GET", "/panel/api/agent/accounts", "adm", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("accounts 应 200，得到 %d: %s", rr.Code, rr.Body.String())
	}
	var list struct {
		OK       bool                `json:"ok"`
		Accounts []agent.AccountView `json:"accounts"`
		Stats    map[string]any      `json:"stats"`
		Models   []map[string]any    `json:"models"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if !list.OK || len(list.Accounts) != 1 || list.Stats["agents"] != float64(1) || len(list.Models) != 2 {
		t.Fatalf("accounts 响应异常: %s", rr.Body.String())
	}
	if list.Accounts[0].Label != "acct-496" || len(list.Accounts[0].Agents) != 1 || list.Accounts[0].Agents[0].ChID != "ch-dm" {
		t.Fatalf("账号视图异常: %+v", list.Accounts[0])
	}
	// 无 admin key 一律 401。
	if rr := doAgentReq(t, mux, "GET", "/panel/api/agent/accounts", "wrong", ""); rr.Code != http.StatusUnauthorized {
		t.Fatalf("错误 key 应 401，得到 %d", rr.Code)
	}

	// 禁用 / 启用 / 刷新 / 删除。
	id := list.Accounts[0].ID
	if rr := doAgentReq(t, mux, "PATCH", "/panel/api/agent/accounts/"+id, "adm", `{"enabled":false}`); rr.Code != http.StatusOK {
		t.Fatalf("禁用失败: %d %s", rr.Code, rr.Body.String())
	}
	if s.Agent.Enabled() {
		t.Error("禁用后池应不可用")
	}
	if rr := doAgentReq(t, mux, "PATCH", "/panel/api/agent/accounts/"+id, "adm", `{"enabled":true}`); rr.Code != http.StatusOK {
		t.Fatalf("启用失败: %d", rr.Code)
	}
	if rr := doAgentReq(t, mux, "POST", "/panel/api/agent/accounts/"+id+"/refresh", "adm", ""); rr.Code != http.StatusOK {
		t.Fatalf("刷新失败: %d %s", rr.Code, rr.Body.String())
	}
	if rr := doAgentReq(t, mux, "DELETE", "/panel/api/agent/accounts/"+id, "adm", ""); rr.Code != http.StatusOK {
		t.Fatalf("删除失败: %d", rr.Code)
	}
	if len(s.Agent.List()) != 0 {
		t.Error("删除后账号应清空")
	}
}

func TestParseAgentSessionCookie(t *testing.T) {
	exp := time.Now().Add(2 * time.Hour).Truncate(time.Millisecond)
	cookie, _ := json.Marshal(map[string]any{
		"accessToken": "tok-a", "refreshToken": "tok-r", "expires": exp.UnixMilli(), "userId": 62231,
	})
	// 多种输入形态：URL 编码的 cookie 值、带前缀的整段 cookie、纯 JSON、access_token 命名。
	inputs := []string{
		url.QueryEscape(string(cookie)),
		"authorized-token=" + url.QueryEscape(string(cookie)) + "; other=1",
		string(cookie),
	}
	for _, in := range inputs {
		a, r, e, err := parseAgentSessionCookie(in)
		if err != nil || a != "tok-a" || r != "tok-r" || !e.Equal(exp) {
			t.Errorf("parse(%q) = %q %q %v %v", in[:min(30, len(in))], a, r, e, err)
		}
	}
	if _, _, _, err := parseAgentSessionCookie("not-a-cookie"); err == nil {
		t.Error("非 JSON 应报错")
	}
	if _, _, _, err := parseAgentSessionCookie(`{"refreshToken":"r"}`); err == nil {
		t.Error("缺 accessToken 应报错")
	}
}

func TestBuildAgentPrompt(t *testing.T) {
	// 单条 user：原样。
	if got := buildAgentPrompt([]chatMessage{{Role: "user", Content: json.RawMessage(`"你好"`)}}); got != "你好" {
		t.Errorf("单条 user = %q", got)
	}
	// content 数组（多段文本）。
	parts := json.RawMessage(`[{"type":"text","text":"a"},{"type":"text","text":"b"}]`)
	if got := buildAgentPrompt([]chatMessage{{Role: "user", Content: parts}}); got != "ab" {
		t.Errorf("多段 content = %q", got)
	}
	// 多轮：带角色标记与指令。
	got := buildAgentPrompt([]chatMessage{
		{Role: "system", Content: json.RawMessage(`"你是翻译"`)},
		{Role: "user", Content: json.RawMessage(`"hello"`)},
		{Role: "assistant", Content: json.RawMessage(`"你好"`)},
		{Role: "user", Content: json.RawMessage(`"world"`)},
	})
	for _, want := range []string{"[system]\n你是翻译", "[user]\nhello", "[assistant]\n你好", "[user]\nworld", "只输出回复内容"} {
		if !strings.Contains(got, want) {
			t.Errorf("多轮提示词缺少 %q:\n%s", want, got)
		}
	}
	// 空内容 → 空串（调用方据此 400）。
	if got := buildAgentPrompt([]chatMessage{{Role: "user", Content: json.RawMessage(`""`)}}); got != "" {
		t.Errorf("空消息应返回空串: %q", got)
	}
	// 含工具调用历史的 assistant 消息：把工具调用写进投影。
	var m chatMessage
	_ = json.Unmarshal([]byte(`{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"weather","arguments":"{\"city\":\"hz\"}"}}]}`), &m)
	got = buildAgentPrompt([]chatMessage{{Role: "user", Content: json.RawMessage(`"天气"`)}, m, {Role: "tool", Content: json.RawMessage(`"晴"`), ToolCallID: "c1"}})
	if !strings.Contains(got, "weather") || !strings.Contains(got, "[tool]") {
		t.Errorf("工具调用历史未投影:\n%s", got)
	}
}

// Agent 通道暂停（SOPHTEAM_AGENT_ENABLED=false → Server.Agent 为 nil）：
// /agent/v1/models 与 /agent/v1/chat/completions 都返回 503 + 固定四键错误体
// （code=agent_paused，不下发内部原因）；面板 Agent 接口 503 并说明已暂停；
// 鉴权顺序不变（无 key 仍 401，不泄露内部状态）。
func TestAgentPausedWhenPoolNil(t *testing.T) {
	s := &Server{AdminKey: "adm", ReqLog: reqlog.New(100)} // Agent 池未加载
	mux := http.NewServeMux()
	RegisterAgentCompat(mux, s)
	s.registerAgent(mux, "/panel/api")

	decode := func(rr *httptest.ResponseRecorder) (code, typ, msg string) {
		var body struct {
			Error struct {
				Message string `json:"message"`
				Type    string `json:"type"`
				Code    string `json:"code"`
				Param   any    `json:"param"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
			t.Fatalf("响应不是 JSON: %s", rr.Body.String())
		}
		return body.Error.Code, body.Error.Type, body.Error.Message
	}

	// 无 key 仍 401（鉴权先于暂停判断）。
	if rr := doAgentReq(t, mux, "GET", "/agent/v1/models", "", ""); rr.Code != http.StatusUnauthorized {
		t.Fatalf("无 key 应 401，得到 %d", rr.Code)
	}
	if rr := doAgentReq(t, mux, "POST", "/agent/v1/chat/completions", "", `{}`); rr.Code != http.StatusUnauthorized {
		t.Fatalf("无 key chat 应 401，得到 %d", rr.Code)
	}

	rr := doAgentReq(t, mux, "GET", "/agent/v1/models", "adm", "")
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("暂停时 models 应 503，得到 %d: %s", rr.Code, rr.Body.String())
	}
	if code, typ, msg := decode(rr); code != "agent_paused" || typ != "server_error" || msg != msgAgentPaused {
		t.Fatalf("models 暂停错误体不对：code=%q type=%q msg=%q", code, typ, msg)
	}

	rr = doAgentReq(t, mux, "POST", "/agent/v1/chat/completions", "adm", `{"model":"GLM-5.3","messages":[{"role":"user","content":"hi"}]}`)
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("暂停时 chat 应 503，得到 %d: %s", rr.Code, rr.Body.String())
	}
	if code, _, _ := decode(rr); code != "agent_paused" {
		t.Fatalf("chat 暂停错误码 = %q，期望 agent_paused", code)
	}

	// 面板接口：503 且提示已暂停（不是 404，前端/运维能区分「暂停」与「不存在」）。
	rr = doAgentReq(t, mux, "GET", "/panel/api/agent/accounts", "adm", "")
	if rr.Code != http.StatusServiceUnavailable || !strings.Contains(rr.Body.String(), "Agent 通道已暂停") {
		t.Fatalf("面板 Agent 接口暂停时应 503 已暂停，得到 %d: %s", rr.Code, rr.Body.String())
	}
}
