package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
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
// 语义边界：引擎是自带工具的 agent，工具由它自己执行。因此
//   - tool_calls 以「已执行」的形式返回（finish_reason 仍是 stop）；
//   - 客户端无法代替执行工具，`tools` 参数不参与协商；
//   - 工具结果通过扩展字段 delta.tool_result 下发，供本项目的页面渲染。

type chatMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	Name       string          `json:"name,omitempty"`
	// ToolCalls 只出现在 assistant 消息上。保留它是为了把「有调用、无结果」的
	// 未闭环历史写进投影文本，否则模型会重复调用同一个工具。
	ToolCalls []toolCall `json:"tool_calls,omitempty"`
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
	msgInvalid           = "The request is invalid. Check the request parameters."
	msgUnsupported       = "This capability is not supported by the current model."
	msgNotFound          = "The requested model was not found."
	msgAuth              = "Invalid or missing API key."
	msgFilter            = "The request was rejected by the content policy."
	msgUnavailable       = "The service is temporarily unavailable."
	msgTimeout           = "The request timed out."
	msgUpstream          = "The upstream returned an invalid response."
	msgInternal          = "An internal error occurred."
	toolResultTextPrefix = "（工具返回："
	toolResultTextSuffix = "）"
)

// toolResultMaxRunes 是工具结果下发的统一上限。
// 流式与非流式对同一请求必须给出一致结果，不能因 stream 取值不同而裁剪不同长度。
// 4000 rune 约等于一屏代码加命令输出，单帧 4KB 对 SSE 无压力。
const toolResultMaxRunes = 4000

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
	// 工具协商：客户端声明的 tools 注册成内嵌 MCP server，由客户端执行后回填。
	// 旧版 functions 字段按 tools 兼容处理。
	tools, toolsErr := parseTools(firstNonEmptyRaw(req.Tools, req.Functions))
	if toolsErr != nil {
		writePublicError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", msgInvalid)
		return
	}
	if toolChoiceNone(req.ToolChoice) {
		tools = nil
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

	// 带工具声明、或本轮是工具回填时，走 MCP 协商路径。
	backfill := lastToolMessages(req.Messages)
	if len(tools) > 0 || len(backfill) > 0 {
		prompt := ""
		if len(backfill) == 0 {
			var ferr error
			prompt, ferr = flattenMessages(req.Messages)
			if ferr != nil {
				writePublicError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", msgInvalid)
				return
			}
		}
		s.chatWithTools(w, r, req, model, prompt, tools)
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
	// 内部元数据一律不进响应：被忽略的参数与 usage 估算来源只写服务端日志。
	if len(ignored) > 0 {
		log.Printf("[chat] model=%s ignored_params=%s", model, strings.Join(ignored, ","))
	}

	// 工作目录不是 Chat Completions 的标准参数，用显式头传递。
	workdir := strings.TrimSpace(r.Header.Get("X-Sophteam-Workdir"))
	if workdir != "" {
		if st, statErr := os.Stat(workdir); statErr != nil || !st.IsDir() {
			writePublicError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", msgInvalid)
			return
		}
	}
	runReq := code.Request{Prompt: prompt, Model: model, PermissionMode: "dont_ask", WorkDir: workdir}
	events, errs, err := s.Code.Stream(r.Context(), runReq)
	if err != nil {
		s.chatMapEngineError(w, err)
		return
	}

	if req.Stream {
		s.chatStream(w, r, model, events, errs)
		return
	}

	out, err := collectCompletion(events, errs)
	if err != nil {
		s.chatMapEngineError(w, err)
		return
	}
	message := map[string]any{"role": "assistant", "content": out.Content}
	if len(out.ToolCalls) > 0 {
		message["tool_calls"] = out.ToolCalls
		message["tool_results"] = out.ToolResults // 本项目扩展：已执行的工具结果
	}
	resp := map[string]any{
		"id":      "chatcmpl-" + randToken(12),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []map[string]any{{
			"index":         0,
			"message":       message,
			"finish_reason": "stop",
		}},
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(resp)
}

type toolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type toolResult struct {
	ToolCallID string `json:"tool_call_id"`
	Content    string `json:"content"`
	IsError    bool   `json:"is_error,omitempty"`
}

type completionResult struct {
	Content     string
	ToolCalls   []toolCall
	ToolResults []toolResult
}

// chatStream 逐块发送 SSE。引擎按整段 assistant 文本给内容，因此每个文本块一条 delta；
// 工具调用与结果分别是 tool_calls 与扩展的 tool_result，收到 result 才给 finish_reason。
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

	errorSent := false
	sendError := func(v any) bool {
		if errorSent {
			return true
		}
		errorSent = true
		return send(v)
	}
	sendUpstreamError := func() bool {
		return sendError(publicError{Error: publicErrorBody{
			Message: msgUpstream, Type: "api_error", Param: nil, Code: "stream_interrupted",
		}})
	}
	doneSent := false
	sendDone := func() bool {
		if doneSent {
			return true
		}
		doneSent = true
		if _, err := fmt.Fprint(w, "data: [DONE]\n\n"); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	if !send(chunk(map[string]any{"role": "assistant"}, nil)) {
		return
	}

	var content strings.Builder
	toolIdx := 0
	finished := false
	seenToolCalls := map[string]bool{}
	for {
		select {
		case <-r.Context().Done():
			return
		case line, ok := <-events:
			if !ok {
				// 已经给出 finish_reason 的流不再补错误帧：终态之后追加 error
				// 会让客户端把成功响应判成失败。
				_ = <-errs
				if !finished {
					if !sendUpstreamError() {
						return
					}
				}
				if !sendDone() {
					return
				}
				return
			}
			evs := parseEngine(line)
			if finished {
				// 终态之后只关心错误事实，其余一律丢弃。
				for _, ev := range evs {
					if ev.Kind == "error" && !sendUpstreamError() {
						return
					}
				}
				continue
			}
			for _, ev := range evs {
				switch ev.Kind {
				case "text":
					content.WriteString(ev.Text)
					if !send(chunk(map[string]any{"content": ev.Text}, nil)) {
						return
					}
				case "tool_use":
					if seenToolCalls[ev.ToolID] {
						continue
					}
					seenToolCalls[ev.ToolID] = true
					delta := map[string]any{"tool_calls": []map[string]any{{
						"index": toolIdx,
						"id":    ev.ToolID,
						"type":  "function",
						"function": map[string]any{
							"name":      ev.Tool,
							"arguments": ev.Args,
						},
					}}}
					toolIdx++
					if !send(chunk(delta, nil)) {
						return
					}
				case "tool_result":
					if !seenToolCalls[ev.ToolID] {
						folded := foldedToolResultText(truncate(ev.Result, toolResultMaxRunes))
						content.WriteString(folded)
						if !send(chunk(map[string]any{"content": folded}, nil)) {
							return
						}
						continue
					}
					if !send(chunk(map[string]any{"tool_result": map[string]any{
						"tool_call_id": ev.ToolID,
						"content":      truncate(ev.Result, toolResultMaxRunes),
						"is_error":     ev.IsError,
					}}, nil)) {
						return
					}
				case "refused":
					if !sendError(publicError{Error: publicErrorBody{
						Message: msgFilter, Type: "invalid_request_error", Param: nil, Code: "content_filter",
					}}) {
						return
					}
					if !sendDone() {
						return
					}
					return
				case "error":
					finished = true
					if !sendUpstreamError() {
						return
					}
				case "result":
					finished = true
					if !send(chunk(map[string]any{}, "stop")) {
						return
					}
				}
			}
		}
	}
}

// collectCompletion 非流式：聚合正文、工具调用与结果，等 result 取终态。
func collectCompletion(events <-chan []byte, errs <-chan error) (completionResult, error) {
	var out completionResult
	var b strings.Builder
	finished := false
	seen := map[string]bool{}
	for line := range events {
		for _, ev := range parseEngine(line) {
			switch ev.Kind {
			case "text":
				b.WriteString(ev.Text)
			case "tool_use":
				if seen[ev.ToolID] {
					continue
				}
				seen[ev.ToolID] = true
				var tc toolCall
				tc.ID = ev.ToolID
				tc.Type = "function"
				tc.Function.Name = ev.Tool
				tc.Function.Arguments = ev.Args
				out.ToolCalls = append(out.ToolCalls, tc)
			case "tool_result":
				if !seen[ev.ToolID] {
					b.WriteString(foldedToolResultText(truncate(ev.Result, toolResultMaxRunes)))
					continue
				}
				out.ToolResults = append(out.ToolResults, toolResult{
					ToolCallID: ev.ToolID,
					Content:    truncate(ev.Result, toolResultMaxRunes),
					IsError:    ev.IsError,
				})
			case "refused":
				return out, errRefused
			case "error":
				return out, errEngine
			case "result":
				finished = true
			}
		}
	}
	if err := <-errs; err != nil {
		return out, err
	}
	if !finished {
		return out, errInterrupted
	}
	out.Content = b.String()
	return out, nil
}

var (
	errRefused     = fmt.Errorf("content filter")
	errEngine      = fmt.Errorf("engine error")
	errInterrupted = fmt.Errorf("stream interrupted")
)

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
			// 有调用、无结果的未闭环历史必须留下痕迹：
			// 静默丢弃会让模型以为没调用过，重复执行同一个工具。
			if len(m.ToolCalls) > 0 {
				b.WriteString("\n（曾调用：")
				for i, tc := range m.ToolCalls {
					if i > 0 {
						b.WriteString("；")
					}
					b.WriteString(tc.Function.Name)
					b.WriteString("(")
					b.WriteString(tc.Function.Arguments)
					b.WriteString(")")
				}
				b.WriteString("，结果未回传）")
			}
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

func foldedToolResultText(result string) string {
	return toolResultTextPrefix + result + toolResultTextSuffix
}

func randToken(n int) string {
	buf := make([]byte, n)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}

func truncate(s string, n int) string {
	if len([]rune(s)) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}
