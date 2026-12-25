package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/rsfree/sophteam2api/internal/agent"
	"github.com/rsfree/sophteam2api/internal/reqlog"
)

// ── SophTeam Agent 前门（/agent/v1）──────────────────────────────────────
//
// 独立于 /code/v1：上游是 SophTeam Agent（sophteam.sophnet.com 的 digital-employee）。
// 账号 = 官网 Web 会话（accessToken + refreshToken），每个 Agent 是一个并发工作单元；
// 一次 chat completion = 向该 Agent 的私聊频道发消息 → 轮询 run → 取回复消息。
//
// 计费口径：Agent 对话消耗账户信控额度（creditLimitScope=SOPHTEAM，新用户 ¥100）
// 与赠送余额，和 Code 通道（SOPHTEAM_CODE / SAT，只认预付）是两套账——这是那
// ¥100 信控唯一能花出去的入口。
//
// 协议：OpenAI Chat Completions / Models 兼容前门；鉴权与 /code/v1 同一套
// （ADMIN_KEY / 面板 API 密钥 / 开关打开的 LOCAL_KEY）。回复不是流式的：
// Agent 的回复消息在 run 结束后一次性出现，stream=true 时先发 role 再整段发 content。

// msgAgentPaused Agent 通道已暂停（SOPHTEAM_AGENT_ENABLED=false）时对客户端公开的固定文案。
const msgAgentPaused = "The agent channel is paused."

// RegisterAgentCompat 挂载 /agent/v1 前门。
func RegisterAgentCompat(mux *http.ServeMux, s *Server) {
	mux.HandleFunc("POST /agent/v1/chat/completions", s.agentChatCompletions)
	mux.HandleFunc("GET /agent/v1/models", s.agentModels)
}

// agentPaused 写「Agent 通道已暂停」的公开错误体（固定四键，不下发内部原因）。
func agentPaused(w http.ResponseWriter) {
	writePublicError(w, http.StatusServiceUnavailable, "server_error", "agent_paused", msgAgentPaused)
}

// registerAgent 挂载面板的 Agent 账号管理接口（p = 面板 API 前缀）。
func (s *Server) registerAgent(mux *http.ServeMux, p string) {
	mux.HandleFunc("GET "+p+"/agent/accounts", s.agentAccountsList)
	mux.HandleFunc("POST "+p+"/agent/accounts", s.agentAccountAdd)
	mux.HandleFunc("PATCH "+p+"/agent/accounts/{id}", s.agentAccountPatch)
	mux.HandleFunc("DELETE "+p+"/agent/accounts/{id}", s.agentAccountDelete)
	mux.HandleFunc("POST "+p+"/agent/accounts/{id}/refresh", s.agentAccountRefresh)
}

// agentDefaultModel 是请求未写 model（或写 auto）时用的默认模型。
func (s *Server) agentDefaultModel() string {
	if m := strings.TrimSpace(s.AgentDefaultModel); m != "" {
		return m
	}
	return "GLM-5.3"
}

func (s *Server) agentTimeout() time.Duration {
	if s.AgentTimeout > 0 {
		return s.AgentTimeout
	}
	return 300 * time.Second
}

// agentModels 返回 SophTeam Agent 的模型目录（OpenAI /v1/models 形态）。
func (s *Server) agentModels(w http.ResponseWriter, r *http.Request) {
	if !s.authorizedCode(r) {
		writePublicError(w, http.StatusUnauthorized, "authentication_error", "invalid_api_key", msgAuth)
		return
	}
	if s.Agent == nil {
		agentPaused(w)
		return
	}
	models := s.Agent.Models(r.Context())
	now := time.Now().Unix()
	out := make([]map[string]any, 0, len(models))
	for _, m := range models {
		out = append(out, map[string]any{
			"id": m.Name(), "object": "model", "created": now, "owned_by": "sophteam-agent",
		})
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": out})
}

// agentChatCompletions 是 /agent/v1/chat/completions：阻塞等待 Agent 回复后一次性返回
// （stream=true 时按 SSE 输出：role 帧 → content 帧 → finish 帧 → [DONE]）。
func (s *Server) agentChatCompletions(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	sw := &statusWriter{ResponseWriter: w}
	w = sw
	rec := reqlog.Entry{At: start, Channel: reqlog.ChannelAgent, Path: r.URL.Path}
	fail := func(status int, typ, code, msg string) {
		rec.Error = fmt.Sprintf("http %d · %s", status, code)
		writePublicError(w, status, typ, code, msg)
	}
	defer func() {
		if sw.status == 0 || sw.status == http.StatusUnauthorized {
			return
		}
		rec.Status = sw.status
		rec.LatencyMS = time.Since(start).Milliseconds()
		if rec.Status >= 400 && rec.Error == "" {
			rec.Error = fmt.Sprintf("http %d", rec.Status)
		}
		if s.ReqLog != nil {
			s.ReqLog.Add(rec)
		}
	}()
	if !s.authorizedCode(r) {
		writePublicError(w, http.StatusUnauthorized, "authentication_error", "invalid_api_key", msgAuth)
		return
	}
	if s.Agent == nil {
		fail(http.StatusServiceUnavailable, "server_error", "agent_paused", msgAgentPaused)
		return
	}
	if !s.Agent.Enabled() {
		fail(http.StatusServiceUnavailable, "server_error", "service_unavailable", msgUnavailable)
		return
	}
	var req chatRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20)).Decode(&req); err != nil {
		fail(http.StatusBadRequest, "invalid_request_error", "invalid_request", msgInvalid)
		return
	}
	rec.Stream = req.Stream
	if req.N != nil && *req.N > 1 {
		fail(http.StatusBadRequest, "invalid_request_error", "unsupported_parameter", msgUnsupported)
		return
	}
	prompt := buildAgentPrompt(req.Messages)
	if prompt == "" {
		fail(http.StatusBadRequest, "invalid_request_error", "invalid_request", msgInvalid)
		return
	}
	modelName := strings.TrimSpace(req.Model)
	if modelName == "" || strings.EqualFold(modelName, "auto") {
		modelName = s.agentDefaultModel()
	}
	rec.Model = modelName

	ctx, cancel := context.WithTimeout(r.Context(), s.agentTimeout())
	defer cancel()
	res, err := s.Agent.Chat(ctx, modelName, prompt)
	if err != nil {
		switch {
		case errors.Is(err, context.Canceled):
			rec.Error = "client canceled"
			return
		case errors.Is(err, context.DeadlineExceeded):
			fail(http.StatusGatewayTimeout, "timeout_error", "upstream_timeout", msgTimeout)
		case errors.Is(err, agent.ErrModelNotFound):
			fail(http.StatusNotFound, "not_found_error", "not_found", msgNotFound)
		case errors.Is(err, agent.ErrNoCapacity):
			fail(http.StatusServiceUnavailable, "server_error", "service_unavailable", msgUnavailable)
		default:
			var ae *agent.Error
			if errors.As(err, &ae) && ae.Status == http.StatusBadRequest {
				fail(http.StatusBadRequest, "invalid_request_error", "invalid_request", msgInvalid)
				return
			}
			log.Printf("[agent] model=%s 失败: %v", modelName, err)
			fail(http.StatusBadGateway, "api_error", "upstream_error", msgUpstream)
		}
		return
	}

	rec.Model = res.Model
	rec.AccountID = res.AccountID
	rec.AccountLabel = res.AccountLabel

	limits := parseOutputLimits(&req)
	content, truncated := limits.truncate(res.Reply)
	// Agent 不回报 token 用量：按字符折算估算（与 /code/v1 的估算口径一致）。
	promptTok := estimateCompletion(prompt)
	compTok := estimateCompletion(content)
	rec.PromptTokens = promptTok
	rec.OutputTokens = compTok
	usage := map[string]any{
		"prompt_tokens":     promptTok,
		"completion_tokens": compTok,
		"total_tokens":      promptTok + compTok,
	}
	id := "chatcmpl-" + randToken(12)
	created := time.Now().Unix()
	finish := finishReason(truncated)

	if !req.Stream {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": id, "object": "chat.completion", "created": created, "model": res.Model,
			"choices": []map[string]any{{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": content},
				"finish_reason": finish,
			}},
			"usage": usage,
		})
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		fail(http.StatusInternalServerError, "server_error", "internal_error", msgInternal)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	send := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
		flusher.Flush()
	}
	chunk := func(delta map[string]any, fr any) map[string]any {
		return map[string]any{
			"id": id, "object": "chat.completion.chunk", "created": created, "model": res.Model,
			"choices": []map[string]any{{"index": 0, "delta": delta, "finish_reason": fr}},
		}
	}
	send(chunk(map[string]any{"role": "assistant"}, nil))
	if content != "" {
		send(chunk(map[string]any{"content": content}, nil))
	}
	send(chunk(map[string]any{}, finish))
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	flusher.Flush()
}

// buildAgentPrompt 把 OpenAI messages 折成一条发给 Agent 的文本：
//   - 只有一条 user 消息：原样发（最常见，体验最好）；
//   - 多条 / 含 system 等：写成带角色标记的对话记录，让 Agent 以助手身份续写最后一条。
func buildAgentPrompt(msgs []chatMessage) string {
	if len(msgs) == 1 && (strings.EqualFold(msgs[0].Role, "user") || strings.TrimSpace(msgs[0].Role) == "") {
		return strings.TrimSpace(contentText(msgs[0].Content))
	}
	var b strings.Builder
	hasContent := false
	for _, m := range msgs {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		if role == "" {
			role = "user"
		}
		text := strings.TrimSpace(contentText(m.Content))
		if text == "" && len(m.ToolCalls) == 0 {
			continue
		}
		if !hasContent {
			b.WriteString("下面是一段对话记录，请以助手身份直接回复最后一条 user 消息（只输出回复内容，不要复述角色标记）：\n\n")
			hasContent = true
		}
		b.WriteString("[" + role + "]\n")
		if text != "" {
			b.WriteString(text)
			b.WriteString("\n")
		}
		for _, tc := range m.ToolCalls {
			b.WriteString("[assistant tool_call] " + tc.Function.Name + " " + tc.Function.Arguments + "\n")
		}
		b.WriteString("\n")
	}
	if !hasContent {
		return ""
	}
	b.WriteString("请直接输出你的回复：")
	return b.String()
}

// ── 面板管理接口（/panel/api/agent/*，只认 ADMIN_KEY）────────────────────

func (s *Server) agentPoolGuard(w http.ResponseWriter, r *http.Request) bool {
	if !s.codeAdmin(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "admin 密钥不正确"})
		return false
	}
	if s.Agent == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Agent 通道已暂停（SOPHTEAM_AGENT_ENABLED=false）"})
		return false
	}
	return true
}

// agentAccountsList 列出 Agent 账号（脱敏）、统计、模型目录与默认模型。
func (s *Server) agentAccountsList(w http.ResponseWriter, r *http.Request) {
	if !s.agentPoolGuard(w, r) {
		return
	}
	models := s.Agent.Models(r.Context())
	ms := make([]map[string]any, 0, len(models))
	for _, m := range models {
		ms = append(ms, map[string]any{
			"id": m.ID, "name": m.Name(), "price_factor": m.PriceFactor, "available": m.Available,
			"kind": m.Kind, "image_input": m.ImageInput,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "accounts": s.Agent.List(), "stats": s.Agent.Stats(),
		"models": ms, "default_model": s.agentDefaultModel(),
	})
}

// parseAgentSessionCookie 从官网 Web 会话里取 accessToken / refreshToken / 过期时间。
// 接受：authorized-token cookie 的原文（URL 编码 JSON 或纯 JSON）、整段 cookie 串
// （含 authorized-token=…）、或已解开的 JSON 对象字符串。
func parseAgentSessionCookie(raw string) (access, refresh string, exp time.Time, err error) {
	str := strings.TrimSpace(raw)
	if str == "" {
		return "", "", time.Time{}, errors.New("缺 cookie：先登录官网复制 authorized-token cookie")
	}
	if i := strings.Index(str, "authorized-token="); i >= 0 {
		str = str[i+len("authorized-token="):]
		if j := strings.IndexAny(str, "; \n"); j >= 0 {
			str = str[:j]
		}
	}
	if dec, e := url.QueryUnescape(str); e == nil && strings.HasPrefix(strings.TrimSpace(dec), "{") {
		str = dec
	}
	var m map[string]any
	if e := json.Unmarshal([]byte(str), &m); e != nil {
		return "", "", time.Time{}, errors.New("cookie 不是 authorized-token JSON")
	}
	get := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		}
		return ""
	}
	access = get("accessToken", "access_token")
	refresh = get("refreshToken", "refresh_token")
	if v, ok := m["expires"].(float64); ok && v > 0 {
		if v > 1e12 {
			exp = time.UnixMilli(int64(v))
		} else {
			exp = time.Unix(int64(v), 0)
		}
	}
	if access == "" {
		return "", "", time.Time{}, errors.New("cookie 里没有 accessToken")
	}
	return access, refresh, exp, nil
}

// agentAccountAdd 添加 Agent 账号：body {label, cookie} 或 {label, access_token[, refresh_token]}。
func (s *Server) agentAccountAdd(w http.ResponseWriter, r *http.Request) {
	if !s.agentPoolGuard(w, r) {
		return
	}
	var req struct {
		Label        string `json:"label"`
		Cookie       string `json:"cookie"`
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体不是合法 JSON"})
		return
	}
	access, refresh := strings.TrimSpace(req.AccessToken), strings.TrimSpace(req.RefreshToken)
	var exp time.Time
	if strings.TrimSpace(req.Cookie) != "" {
		a2, r2, e2, err := parseAgentSessionCookie(req.Cookie)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		access, refresh, exp = a2, r2, e2
	}
	if access == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺 accessToken / cookie"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	v, err := s.Agent.AddAccount(ctx, req.Label, access, refresh, exp)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, agent.ErrNoAgents) {
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "account": v})
}

// agentAccountPatch 启用 / 禁用账号：body {enabled: bool}。
func (s *Server) agentAccountPatch(w http.ResponseWriter, r *http.Request) {
	if !s.agentPoolGuard(w, r) {
		return
	}
	var req struct {
		Enabled *bool `json:"enabled"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil || req.Enabled == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体需为 {\"enabled\":true|false}"})
		return
	}
	if !s.Agent.SetEnabled(r.PathValue("id"), *req.Enabled) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "账号不存在"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// agentAccountDelete 删除账号。
func (s *Server) agentAccountDelete(w http.ResponseWriter, r *http.Request) {
	if !s.agentPoolGuard(w, r) {
		return
	}
	if !s.Agent.RemoveAccount(r.PathValue("id")) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "账号不存在"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// agentAccountRefresh 清空错误并重新发现 Agent（刷新频道 / 模型缓存）。
func (s *Server) agentAccountRefresh(w http.ResponseWriter, r *http.Request) {
	if !s.agentPoolGuard(w, r) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	if err := s.Agent.RefreshAccount(ctx, r.PathValue("id")); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "accounts": s.Agent.List()})
}
