package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/rsfree/sophteam2api/internal/code"
)

// chatCompat 把 SophCode 引擎投影成 OpenAI Chat Completions。
//
// 前门：POST /code/v1/chat/completions（与号池的 /v1/* 并存，不抢路径）。
// 契约：公开错误体固定四键；不泄露上游 message / request id / URL / 异常字符串；
// 流式缺终态不伪造 stop。
//
// 这不是「同构透传」：引擎是带工具的多轮 agent，这里只取最终的 assistant 文本。
// 工具调用不向上游暴露（tools/tool_choice 一律 400 unsupported_parameter），
// 以免给出一个语义不完整的 tool_calls。

type chatMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	Name       string          `json:"name,omitempty"`
}

type chatRequest struct {
	Model               string          `json:"model"`
	Messages            []chatMessage   `json:"messages"`
	Stream              bool            `json:"stream"`
	Tools               json.RawMessage `json:"tools,omitempty"`
	ToolChoice          json.RawMessage `json:"tool_choice,omitempty"`
	Functions           json.RawMessage `json:"functions,omitempty"`
	MaxTokens           *int            `json:"max_tokens,omitempty"`
	MaxCompletionTokens *int            `json:"max_completion_tokens,omitempty"`
	Temperature         *float64        `json:"temperature,omitempty"`
	TopP                *float64        `json:"top_p,omitempty"`
	Stop                json.RawMessage `json:"stop,omitempty"`
	N                   *int            `json:"n,omitempty"`
}

type publicError struct {
	Error publicErrorBody `json:"error"`
}

type publicErrorBody struct {
	Message string  `json:"message"`
	Type    string  `json:"type"`
	Param   *string `json:"param"`
	Code    string  `json:"code"`
}

// 固定文案表：绝不拼接上游文本。
const (
	msgInvalid     = "The request is invalid. Check the request parameters."
	msgUnsupported = "This capability is not supported by the current model."
	msgNotFound    = "The requested model was not found."
	msgAuth        = "Invalid or missing API key."
	msgQuota       = "The account has insufficient quota."
	msgFilter      = "The request was rejected by the content policy."
	msgUnavailable = "The service is temporarily unavailable."
	msgTimeout     = "The request timed out."
	msgUpstream    = "The upstream returned an invalid response."
	msgInternal    = "An internal error occurred."
)

func writePublicError(w http.ResponseWriter, status int, typ, code, message string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(publicError{Error: publicErrorBody{
		Message: message,
		Type:    typ,
		Param:   nil,
		Code:    code,
	}})
}

// RegisterChatCompat 挂载 OpenAI 兼容前门。
func RegisterChatCompat(mux *http.ServeMux, s *Server) {
	mux.HandleFunc("POST /code/v1/chat/completions", s.chatCompletions)
	mux.HandleFunc("POST /chat/completions", s.chatCompletions)
	mux.HandleFunc("GET /code/v1/models", s.chatModels)
}

// 目录缓存放包级，避免给 Server 增加字段（该结构有其他会话在改）。
var (
	catalogMu    sync.Mutex
	catalogBySrv = map[*Server]*catalogEntry{}
)

type catalogEntry struct {
	models []code.Model
	at     time.Time
}

func (s *Server) chatModels(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		writePublicError(w, http.StatusUnauthorized, "authentication_error", "invalid_api_key", msgAuth)
		return
	}
	models, err := s.codeCatalog(r.Context())
	if err != nil {
		writePublicError(w, http.StatusServiceUnavailable, "server_error", "service_unavailable", msgUnavailable)
		return
	}
	out := make([]map[string]any, 0, len(models))
	for _, m := range models {
		out = append(out, map[string]any{
			"id":       m.Value,
			"object":   "model",
			"created":  time.Now().Unix(),
			"owned_by": "sophteam",
		})
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": out})
}

func (s *Server) chatCompletions(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		writePublicError(w, http.StatusUnauthorized, "authentication_error", "invalid_api_key", msgAuth)
		return
	}
	if s.Code == nil {
		writePublicError(w, http.StatusServiceUnavailable, "server_error", "service_unavailable", msgUnavailable)
		return
	}

	var req chatRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20)).Decode(&req); err != nil {
		writePublicError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", msgInvalid)
		return
	}
	// 未支持的能力显式拒绝，不静默丢参数。
	if len(req.Tools) > 0 || len(req.ToolChoice) > 0 || len(req.Functions) > 0 {
		writePublicError(w, http.StatusBadRequest, "invalid_request_error", "unsupported_parameter", msgUnsupported)
		return
	}
	if req.N != nil && *req.N > 1 {
		writePublicError(w, http.StatusBadRequest, "invalid_request_error", "unsupported_parameter", msgUnsupported)
		return
	}
	if len(req.Messages) == 0 {
		writePublicError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", msgInvalid)
		return
	}

	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = "auto"
	}
	if !s.chatModelAllowed(r, model) {
		writePublicError(w, http.StatusNotFound, "not_found_error", "not_found", msgNotFound)
		return
	}

	prompt, err := flattenMessages(req.Messages)
	if err != nil {
		writePublicError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", msgInvalid)
		return
	}

	// 引擎不接受采样/长度类参数：显式在响应头列出被忽略的项，避免「静默丢弃」。
	var ignored []string
	if req.Temperature != nil {
		ignored = append(ignored, "temperature")
	}
	if req.TopP != nil {
		ignored = append(ignored, "top_p")
	}
	if len(req.Stop) > 0 {
		ignored = append(ignored, "stop")
	}
	if req.MaxTokens != nil || req.MaxCompletionTokens != nil {
		ignored = append(ignored, "max_tokens")
	}
	if len(ignored) > 0 {
		w.Header().Set("X-Sophteam-Ignored-Params", strings.Join(ignored, ","))
	}

	runReq := code.Request{Prompt: prompt, Model: model, PermissionMode: "dont_ask"}
	events, errs, err := s.Code.Stream(r.Context(), runReq)
	if err != nil {
		s.chatMapEngineError(w, err)
		return
	}

	if req.Stream {
		s.chatStream(w, r, model, events, errs)
		return
	}

	content, finish, err := collectCompletion(events, errs)
	if err != nil {
		s.chatMapEngineError(w, err)
		return
	}
	resp := map[string]any{
		"id":      "chatcmpl-" + randToken(12),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []map[string]any{{
			"index":         0,
			"message":       map[string]any{"role": "assistant", "content": content},
			"finish_reason": finish,
		}},
		"usage": map[string]any{"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0},
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(resp)
}

// chatStream 逐块发送 SSE。引擎按「整段 assistant 文本」给内容，
// 因此每个文本块一条 delta；收到 result 才给 finish_reason。
func (s *Server) chatStream(w http.ResponseWriter, r *http.Request, model string, events <-chan []byte, errs <-chan error) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writePublicError(w, http.StatusInternalServerError, "server_error", "internal_error", msgInternal)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	id := "chatcmpl-" + randToken(12)
	created := time.Now().Unix()

	send := func(v any) bool {
		b, _ := json.Marshal(v)
		if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	chunk := func(delta map[string]any, finish any) map[string]any {
		return map[string]any{
			"id": id, "object": "chat.completion.chunk", "created": created, "model": model,
			"choices": []map[string]any{{"index": 0, "delta": delta, "finish_reason": finish}},
		}
	}

	if !send(chunk(map[string]any{"role": "assistant"}, nil)) {
		return
	}

	finished := false
	for {
		select {
		case <-r.Context().Done():
			return
		case line, ok := <-events:
			if !ok {
				// 轮到 errs：有错就发 error 帧，不伪造 stop。
				if err := <-errs; err != nil {
					send(publicError{Error: publicErrorBody{
						Message: msgUpstream, Type: "api_error", Param: nil, Code: "stream_interrupted",
					}})
				} else if !finished {
					send(publicError{Error: publicErrorBody{
						Message: msgUpstream, Type: "api_error", Param: nil, Code: "stream_interrupted",
					}})
				}
				_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
				flusher.Flush()
				return
			}
			ev, text := parseEngineEvent(line)
			if ev == "assistant_text" && text != "" {
				if !send(chunk(map[string]any{"content": text}, nil)) {
					return
				}
				continue
			}
			if ev == "result" {
				finished = true
				if !send(chunk(map[string]any{}, "stop")) {
					return
				}
				_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
				flusher.Flush()
				return
			}
			if ev == "refused" {
				send(publicError{Error: publicErrorBody{
					Message: msgFilter, Type: "invalid_request_error", Param: nil, Code: "content_filter",
				}})
				_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
				flusher.Flush()
				return
			}
		}
	}
}

// collectCompletion 非流式：聚合 assistant 文本，等 result 取终态。
func collectCompletion(events <-chan []byte, errs <-chan error) (string, string, error) {
	var b strings.Builder
	finish := ""
	for line := range events {
		ev, text := parseEngineEvent(line)
		switch ev {
		case "assistant_text":
			b.WriteString(text)
		case "result":
			finish = "stop"
		case "refused":
			return "", "", errRefused
		case "error":
			return "", "", errEngine
		}
	}
	if err := <-errs; err != nil {
		return "", "", err
	}
	if finish == "" {
		return "", "", errInterrupted
	}
	return b.String(), finish, nil
}

var (
	errRefused     = fmt.Errorf("content filter")
	errEngine      = fmt.Errorf("engine error")
	errInterrupted = fmt.Errorf("stream interrupted")
)

// parseEngineEvent 从引擎 JSON 行里抽事实：assistant 文本 / result / 拒答。
func parseEngineEvent(line []byte) (kind, text string) {
	var probe struct {
		Type      string `json:"type"`
		Subtype   string `json:"subtype"`
		IsError   bool   `json:"is_error"`
		ErrorCode int    `json:"error_code"`
		Message   struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &probe) != nil {
		return "", ""
	}
	switch probe.Type {
	case "assistant":
		var b strings.Builder
		for _, c := range probe.Message.Content {
			if c.Type == "text" {
				b.WriteString(c.Text)
			}
		}
		if b.Len() > 0 {
			return "assistant_text", b.String()
		}
		return "assistant", ""
	case "result":
		if probe.IsError && probe.ErrorCode == 406 {
			return "refused", ""
		}
		if probe.IsError {
			return "error", ""
		}
		return "result", ""
	}
	return "", ""
}

func (s *Server) chatMapEngineError(w http.ResponseWriter, err error) {
	switch {
	case err == nil:
		writePublicError(w, http.StatusBadGateway, "api_error", "upstream_error", msgUpstream)
	case err == errRefused:
		writePublicError(w, http.StatusBadRequest, "invalid_request_error", "content_filter", msgFilter)
	case err == errInterrupted:
		writePublicError(w, http.StatusBadGateway, "api_error", "stream_interrupted", msgUpstream)
	case strings.Contains(err.Error(), "未登录"):
		writePublicError(w, http.StatusServiceUnavailable, "server_error", "service_unavailable", msgUnavailable)
	case strings.Contains(err.Error(), "超时"), strings.Contains(err.Error(), "timeout"):
		writePublicError(w, http.StatusGatewayTimeout, "timeout_error", "upstream_timeout", msgTimeout)
	default:
		writePublicError(w, http.StatusBadGateway, "api_error", "invalid_upstream_response", msgUpstream)
	}
}

// chatModelAllowed 校验模型名；目录取不到时放行（由引擎给出真实失败）。
func (s *Server) chatModelAllowed(r *http.Request, model string) bool {
	models, err := s.codeCatalog(r.Context())
	if err != nil {
		return true
	}
	for _, m := range models {
		if m.Value == model {
			return true
		}
	}
	return false
}

// flattenMessages 把对话压成引擎可读的文本记录。
// tool 结果按契约折叠成文本，不伪造 tool_calls；system 作为前置指令。
func flattenMessages(msgs []chatMessage) (string, error) {
	var b strings.Builder
	for _, m := range msgs {
		text := contentText(m.Content)
		switch m.Role {
		case "system", "developer":
			b.WriteString("系统指令：")
			b.WriteString(text)
			b.WriteString("\n\n")
		case "user":
			b.WriteString("用户：")
			b.WriteString(text)
			b.WriteString("\n\n")
		case "assistant":
			b.WriteString("助手：")
			b.WriteString(text)
			b.WriteString("\n\n")
		case "tool", "function":
			b.WriteString("（工具返回：")
			b.WriteString(text)
			b.WriteString("）\n\n")
		default:
			return "", fmt.Errorf("unsupported role")
		}
	}
	b.WriteString("请回复最后一条用户消息。")
	return b.String(), nil
}

func contentText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) == nil {
		var b strings.Builder
		for _, p := range parts {
			if p.Type == "text" {
				b.WriteString(p.Text)
			}
		}
		return b.String()
	}
	return ""
}

func randToken(n int) string {
	buf := make([]byte, n)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}

// codeCatalog 缓存模型目录：Catalog 要拉起引擎做一次握手，不能每个请求都跑。
func (s *Server) codeCatalog(ctx context.Context) ([]code.Model, error) {
	catalogMu.Lock()
	defer catalogMu.Unlock()
	if e := catalogBySrv[s]; e != nil && time.Since(e.at) < 10*time.Minute {
		return e.models, nil
	}
	models, err := s.Code.Catalog(ctx)
	if err != nil {
		return nil, err
	}
	catalogBySrv[s] = &catalogEntry{models: models, at: time.Now()}
	return models, nil
}
