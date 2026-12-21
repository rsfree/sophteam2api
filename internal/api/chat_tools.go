package api

// 客户端工具调用：把 OpenAI 的 tools 映射成内嵌 MCP server，
// 由引擎回调、客户端执行、再回填。这是「投影」与「协商」的分界。
//
// 生命周期：
//
//   第 1 轮（有 tools，无 role:tool）
//     起 Session → 引擎发 tools/call → 挂起 → 返回 finish_reason=tool_calls
//     会话留在池里，按 tool_call_id 索引
//
//   第 2 轮（带 role:tool）
//     按 tool_call_id 找回会话 → Respond 回填 → 引擎继续 → 下一批调用或最终回答
//
// 池里的会话是真实进程：不回填也不 Close 会一直占内存与引擎配额，
// 因此带 TTL 的后台回收是必需项，不是优化项。

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/rsfree/sophteam2api/internal/code"
	"github.com/rsfree/sophteam2api/internal/mcp"
)

const (
	// toolCollectWindow 收并行工具调用的静默窗口。
	// 引擎在等回填时不会再发事件，所以窗口结束后可以安全返回。
	toolCollectWindow = 120 * time.Millisecond
	// toolSessionTTL 会话在池里的最长存活时间。
	toolSessionTTL = 10 * time.Minute
)

type openAIFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

// openAITool 同时兼容两种线格式：
//
//	tools:     {"type":"function","function":{"name":...}}
//	functions: {"name":...,"description":...,"parameters":...}   ← 旧字段，少一层
type openAITool struct {
	Type     string          `json:"type"`
	Function *openAIFunction `json:"function"`
	openAIFunction
}

// parseTools 把 OpenAI tools / 旧版 functions 转成 MCP 工具定义。
// parameters 是 JSON Schema，与 MCP 的 inputSchema 同构，逐字节透传。
func parseTools(raw json.RawMessage) ([]mcp.Tool, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var list []openAITool
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("tools 不是合法数组")
	}
	out := make([]mcp.Tool, 0, len(list))
	for _, t := range list {
		fn := t.Function
		if fn == nil {
			// 旧版 functions 形态：字段直接平铺。
			fn = &t.openAIFunction
		} else if t.Type != "" && t.Type != "function" {
			// 只支持 type=function；其它类型（内置 web_search 等）显式拒绝，
			// 静默忽略会让客户端以为工具已生效。
			return nil, fmt.Errorf("不支持的工具类型: %s", t.Type)
		}
		if strings.TrimSpace(fn.Name) == "" {
			return nil, fmt.Errorf("工具缺少 name")
		}
		out = append(out, mcp.Tool{
			Name:        fn.Name,
			Description: fn.Description,
			InputSchema: fn.Parameters,
		})
	}
	return out, nil
}

// toolChoiceNone 判断客户端是否要求禁用工具。
func toolChoiceNone(raw json.RawMessage) bool {
	return strings.Contains(string(raw), `"none"`)
}

// firstNonEmptyRaw 返回第一个非空的 JSON 片段，用于 tools / functions 兼容。
func firstNonEmptyRaw(vals ...json.RawMessage) json.RawMessage {
	for _, v := range vals {
		if len(v) > 0 && string(v) != "null" {
			return v
		}
	}
	return nil
}

// prepareToolTurn 决定本轮按哪条路径处理，并生成新会话所需的 prompt。
//
// 顺序是硬约束：脏历史折叠必须在生成 prompt 之前，否则孤儿工具结果进不了
// 引擎（实测表现为模型对折叠内容一无所知，回一句「Ready — what would you
// like me to work on」）。回填轮不需要 prompt，直接返回空串。
func prepareToolTurn(req *chatRequest) (string, []chatMessage, error) {
	if msgs, folded := foldOrphanToolResults(req.Messages); folded > 0 {
		req.Messages = msgs
	}
	backfill := lastToolMessages(req.Messages)
	if len(backfill) > 0 {
		return "", backfill, nil
	}
	prompt, err := flattenMessages(req.Messages)
	if err != nil {
		return "", nil, err
	}
	return prompt, nil, nil
}

// lastToolMessages 取出最后一段连续的 role:tool 消息（一次回填可能多个）。
func lastToolMessages(msgs []chatMessage) []chatMessage {
	var out []chatMessage
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role != "tool" && msgs[i].Role != "function" {
			break
		}
		out = append([]chatMessage{msgs[i]}, out...)
	}
	return out
}

// foldOrphanToolResults 把找不到挂起会话的工具结果折叠成用户文本。
//
// 这是 agent CLI 上下文压缩、工具中断后的典型脏历史：直接回 404 会让用户
// 只能弃会话。按适配契约，孤儿结果折叠成文本不丢语义，模型能准确复述。
// 同一 id 重复出现时只有第一次可能命中，其余按孤儿处理。
func foldOrphanToolResults(msgs []chatMessage) ([]chatMessage, int) {
	seen := map[string]bool{}
	out := make([]chatMessage, 0, len(msgs))
	folded := 0
	for _, m := range msgs {
		if m.Role != "tool" && m.Role != "function" {
			out = append(out, m)
			continue
		}
		id := strings.TrimSpace(m.ToolCallID)
		duplicate := id != "" && seen[id]
		if id != "" {
			seen[id] = true
		}
		if !duplicate && id != "" && toolsPool.peek(id) != nil {
			out = append(out, m)
			continue
		}
		quoted, _ := json.Marshal("（工具返回：" + contentText(m.Content) + "）")
		out = append(out, chatMessage{Role: "user", Content: quoted})
		folded++
	}
	return out, folded
}

// toolCallID 把 MCP 的 JSON-RPC id 规范成 OpenAI 的 tool_call_id 字符串。
// MCP id 可能是数字 1 或字符串 "c1"，OpenAI 要求字符串。
func toolCallID(id json.RawMessage) string {
	s := strings.TrimSpace(string(id))
	if unq := strings.Trim(s, `"`); unq != s {
		return unq
	}
	return s
}

// ── 会话池 ────────────────────────────────────────────────

type toolSession struct {
	sess   *code.Session
	mcpIDs map[string]json.RawMessage // tool_call_id → MCP JSON-RPC id
	at     time.Time
}

type toolPool struct {
	mu   sync.Mutex
	byID map[string]*toolSession
}

var toolsPool = &toolPool{byID: map[string]*toolSession{}}

func (p *toolPool) put(ids []string, ts *toolSession, idMap map[string]json.RawMessage) {
	p.mu.Lock()
	defer p.mu.Unlock()
	ts.mcpIDs = idMap
	ts.at = time.Now()
	for _, id := range ids {
		p.byID[id] = ts
	}
}

// take 取出会话并从索引里移除指定 id；会话本身仍可被其它 id 引用
// （并行调用会共享同一个 Session）。
func (p *toolPool) take(id string) *toolSession {
	p.mu.Lock()
	defer p.mu.Unlock()
	ts := p.byID[id]
	if ts == nil {
		return nil
	}
	delete(p.byID, id)
	ts.at = time.Now()
	return ts
}

// peek 只读查询，不消耗。用于判定某个 tool 消息是不是孤儿。
func (p *toolPool) peek(id string) *toolSession {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.byID[id]
}

func (p *toolPool) release(ts *toolSession) {
	p.mu.Lock()
	for id, v := range p.byID {
		if v == ts {
			delete(p.byID, id)
		}
	}
	p.mu.Unlock()
}

// gc 回收过期会话。会话是真实进程，漏回收会累积占用。
func (p *toolPool) gc() {
	p.mu.Lock()
	var dead []*toolSession
	seen := map[*toolSession]bool{}
	for id, ts := range p.byID {
		if time.Since(ts.at) > toolSessionTTL && !seen[ts] {
			seen[ts] = true
			dead = append(dead, ts)
		}
		delete(p.byID, id)
	}
	p.mu.Unlock()
	for _, ts := range dead {
		ts.sess.Close()
	}
}

func init() {
	go func() {
		t := time.NewTicker(time.Minute)
		for range t.C {
			toolsPool.gc()
		}
	}()
}

// ── 一轮驱动 ──────────────────────────────────────────────

type turnOutcome struct {
	Text    string
	Calls   []mcp.Call
	Refused bool
	Err     error
	// Engine 是本轮的扣费与耗时；工具调用轮（无 result）为零值。
	Engine engineMeta
}

// driveTurn 读到「引擎给出最终结果」或「引擎发起工具调用」为止。
// onText 非空时逐段下发正文（流式用）。
func driveTurn(ctx context.Context, sess *code.Session, onText func(string)) *turnOutcome {
	var b strings.Builder
	var meta engineMeta
	emit := func(t string) {
		b.WriteString(t)
		if onText != nil {
			onText(t)
		}
	}
	for {
		// 先非阻塞地把已到达的事件消费掉：事件流是有序的（正文先于工具调用），
		// 而 select 在多通道就绪时随机选择，直接双通道 select 会丢掉挂起前的正文。
		select {
		case line, ok := <-sess.Events:
			if !ok {
				return finishOnEOF(b.String(), sess, meta)
			}
			if kind, err := applyEvents(line, emit, &meta); kind != turnNone {
				out := &turnOutcome{Text: b.String(), Err: err, Engine: meta}
				out.Refused = kind == turnRefused
				return out
			}
			continue
		default:
		}

		select {
		case <-ctx.Done():
			return &turnOutcome{Text: b.String(), Err: ctx.Err()}

		case call, ok := <-sess.Calls:
			if !ok {
				return &turnOutcome{Text: b.String(), Err: fmt.Errorf("会话已结束")}
			}
			calls := []mcp.Call{call}
			// 并行调用会连发多条 mcp_message，用静默窗口收齐。
			deadline := time.After(toolCollectWindow)
			collecting := true
			for collecting {
				select {
				case c, ok := <-sess.Calls:
					if !ok {
						collecting = false
						continue
					}
					calls = append(calls, c)
				case <-deadline:
					collecting = false
				case <-ctx.Done():
					return &turnOutcome{Text: b.String(), Calls: calls, Err: ctx.Err()}
				}
			}
			return &turnOutcome{Text: b.String(), Calls: calls}

		case line, ok := <-sess.Events:
			if !ok {
				return finishOnEOF(b.String(), sess, meta)
			}
			if kind, err := applyEvents(line, emit, &meta); kind != turnNone {
				out := &turnOutcome{Text: b.String(), Err: err, Engine: meta}
				out.Refused = kind == turnRefused
				return out
			}
		}
	}
}

// finishOnEOF 处理事件流提前关闭：必须报错，不能伪造成功终态。
func finishOnEOF(text string, sess *code.Session, meta engineMeta) *turnOutcome {
	if err := <-sess.Errs; err != nil {
		return &turnOutcome{Text: text, Err: err, Engine: meta}
	}
	return &turnOutcome{Text: text, Err: fmt.Errorf("事件流提前结束"), Engine: meta}
}

// turnEnd 表示本轮为何终结。
type turnEnd int

const (
	turnNone turnEnd = iota
	turnResult
	turnRefused
	turnErr
)

// applyEvents 应用一条引擎事件，返回终结类型。
// 不在这里构造 turnOutcome：正文要由调用方用当前累积值补上，
// 否则「终结前最后一段正文」会丢。
func applyEvents(line []byte, emit func(string), meta *engineMeta) (turnEnd, error) {
	for _, ev := range parseEngine(line) {
		switch ev.Kind {
		case "text":
			emit(ev.Text)
		case "refused":
			return turnRefused, nil
		case "error":
			return turnErr, fmt.Errorf("引擎返回错误")
		case "result":
			if meta != nil {
				*meta = engineMeta{
					Credits:         ev.Credits,
					NumTurns:        ev.NumTurns,
					DurationMS:      ev.DurationMS,
					Ratio:           ev.Ratio,
					InputTokens:     ev.InputTokens,
					OutputTokens:    ev.OutputTokens,
					CacheReadTokens: ev.CacheReadTokens,
				}
			}
			return turnResult, nil
		}
	}
	return turnNone, nil
}

// chatWithTools 处理带工具声明或工具回填的请求。
func (s *Server) chatWithTools(w http.ResponseWriter, r *http.Request, req chatRequest, model, prompt string, tools []mcp.Tool) {
	ctx := r.Context()

	// 回填轮：按 tool_call_id 找回会话并写入结果。
	if backfill := lastToolMessages(req.Messages); len(backfill) > 0 {
		s.resumeWithToolResults(w, r, req, model, backfill)
		return
	}

	workdir, wdOK := s.Chat.ResolveWorkDir(r.Header.Get("X-Sophteam-Workdir"))
	if !wdOK {
		writePublicError(w, http.StatusBadRequest, "invalid_request_error", "workdir_denied", msgWorkDirDenied)
		return
	}

	// 会话必须脱离 HTTP 请求的生命周期：本轮返回后客户端还要执行工具再回填，
	// 用 r.Context() 会在响应写出时取消，把引擎一起杀掉（write |1: file already closed）。
	// 生命周期交给 Session 自己的超时与 Close。
	think, _ := parseThink(&req) // 外层 chatCompletions 已校验
	sess, err := s.Code.RunSession(context.Background(), code.Request{
		Prompt:          prompt,
		Model:           model,
		PermissionMode:  s.Chat.permission(),
		WorkDir:         workdir,
		MCPTools:        tools,
		Thinking:        think.Mode,
		ThinkingBudget:  think.Budget,
		ReasoningEffort: think.Effort,
	})
	if err != nil {
		s.chatMapEngineError(w, err)
		return
	}

	out := driveTurn(ctx, sess, nil)
	if out.Err != nil {
		sess.Close()
		s.chatMapEngineError(w, out.Err)
		return
	}
	if out.Refused {
		sess.Close()
		writePublicError(w, http.StatusBadRequest, "invalid_request_error", "content_filter", msgFilter)
		return
	}
	if len(out.Calls) == 0 {
		sess.Close()
		s.writeToolTurnText(w, req.Stream, model, out.Text, out.Engine)
		return
	}

	// 挂起：会话进池，等客户端执行完工具再回填。
	ids := make([]string, 0, len(out.Calls))
	idMap := make(map[string]json.RawMessage, len(out.Calls))
	calls := make([]toolCall, 0, len(out.Calls))
	for _, c := range out.Calls {
		id := toolCallID(c.ID)
		ids = append(ids, id)
		idMap[id] = c.ID
		var tc toolCall
		tc.ID = id
		tc.Type = "function"
		tc.Function.Name = c.Name
		tc.Function.Arguments = string(c.Arguments)
		calls = append(calls, tc)
	}
	toolsPool.put(ids, &toolSession{sess: sess}, idMap)

	s.writeToolTurnCalls(w, req.Stream, model, out.Text, calls, out.Engine)
}

// resumeWithToolResults 把客户端的工具结果回填给挂起的会话。
func (s *Server) resumeWithToolResults(w http.ResponseWriter, r *http.Request, req chatRequest, model string, backfill []chatMessage) {
	ctx := r.Context()
	var first *toolSession
	var firstID string
	for _, m := range backfill {
		id := strings.TrimSpace(m.ToolCallID)
		if id == "" {
			writePublicError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", msgInvalid)
			return
		}
		ts := toolsPool.take(id)
		if ts == nil {
			// 会话已过期或不存在：明确告知，不要静默重开一轮
			// （重开会让模型重复劳动，且历史里的工具结果对不上）。
			writePublicError(w, http.StatusNotFound, "not_found_error", "not_found", msgNotFound)
			return
		}
		if first == nil {
			first, firstID = ts, id
		}
		mcpID := ts.mcpIDs[id]
		delete(ts.mcpIDs, id)
		if err := ts.sess.Respond(mcpID, []string{contentText(m.Content)}, false); err != nil {
			ts.sess.Close()
			s.chatMapEngineError(w, err)
			return
		}
	}
	if first == nil {
		writePublicError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", msgInvalid)
		return
	}

	out := driveTurn(ctx, first.sess, nil)
	if out.Err != nil {
		first.sess.Close()
		s.chatMapEngineError(w, out.Err)
		return
	}
	if out.Refused {
		first.sess.Close()
		writePublicError(w, http.StatusBadRequest, "invalid_request_error", "content_filter", msgFilter)
		return
	}
	if len(out.Calls) == 0 {
		first.sess.Close()
		s.writeToolTurnText(w, req.Stream, model, out.Text, out.Engine)
		return
	}

	ids := make([]string, 0, len(out.Calls))
	idMap := make(map[string]json.RawMessage, len(out.Calls))
	calls := make([]toolCall, 0, len(out.Calls))
	for _, c := range out.Calls {
		id := toolCallID(c.ID)
		ids = append(ids, id)
		idMap[id] = c.ID
		var tc toolCall
		tc.ID = id
		tc.Type = "function"
		tc.Function.Name = c.Name
		tc.Function.Arguments = string(c.Arguments)
		calls = append(calls, tc)
	}
	toolsPool.put(ids, &toolSession{sess: first.sess}, idMap)
	_ = firstID
	s.writeToolTurnCalls(w, req.Stream, model, out.Text, calls, out.Engine)
}

// ── 输出 ──────────────────────────────────────────────────

func (s *Server) writeToolTurnText(w http.ResponseWriter, stream bool, model, text string, meta engineMeta) {
	if !stream {
		resp := map[string]any{
			"id": "chatcmpl-" + randToken(12), "object": "chat.completion", "created": time.Now().Unix(),
			"model": model,
			"choices": []map[string]any{{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": text},
				"finish_reason": "stop",
			}},
			// 工具路径此前漏了 usage：客户端在这里拿不到任何用量信息。
			"usage": usageMap(meta, text, s.usageWindow(model)),
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}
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
	chunkOf := func(delta map[string]any, finish any) map[string]any {
		return map[string]any{
			"id": id, "object": "chat.completion.chunk", "created": created, "model": model,
			"choices": []map[string]any{{"index": 0, "delta": delta, "finish_reason": finish}},
		}
	}
	frame := func(delta map[string]any, finish any) {
		b, _ := json.Marshal(chunkOf(delta, finish))
		fmt.Fprintf(w, "data: %s\n\n", b)
	}
	frame(map[string]any{"role": "assistant"}, nil)
	if text != "" {
		frame(map[string]any{"content": text}, nil)
	}
	// 流式末帧前补标准 usage chunk（此位置此前放的是 _engine 扩展字段）。
	if u := usageMap(meta, text, s.usageWindow(model)); len(u) > 0 {
		if b, err := json.Marshal(map[string]any{
			"id": id, "object": "chat.completion.chunk", "created": created, "model": model,
			"choices": []map[string]any{}, "usage": u,
		}); err == nil {
			fmt.Fprintf(w, "data: %s\n\n", b)
		}
	}
	last := chunkOf(map[string]any{}, "stop")
	if b, err := json.Marshal(last); err == nil {
		fmt.Fprintf(w, "data: %s\n\n", b)
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
	flusher.Flush()
}

func (s *Server) writeToolTurnCalls(w http.ResponseWriter, stream bool, model, text string, calls []toolCall, meta engineMeta) {
	if !stream {
		msg := map[string]any{"role": "assistant", "content": text}
		msg["tool_calls"] = calls
		resp := map[string]any{
			"id": "chatcmpl-" + randToken(12), "object": "chat.completion", "created": time.Now().Unix(),
			"model": model,
			"choices": []map[string]any{{
				"index":         0,
				"message":       msg,
				"finish_reason": "tool_calls",
			}},
			"usage": usageMap(meta, text, s.usageWindow(model)),
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}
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
	chunkOf := func(delta map[string]any, finish any) map[string]any {
		return map[string]any{
			"id": id, "object": "chat.completion.chunk", "created": created, "model": model,
			"choices": []map[string]any{{"index": 0, "delta": delta, "finish_reason": finish}},
		}
	}
	frame := func(delta map[string]any, finish any) {
		b, _ := json.Marshal(chunkOf(delta, finish))
		fmt.Fprintf(w, "data: %s\n\n", b)
	}
	frame(map[string]any{"role": "assistant"}, nil)
	if text != "" {
		frame(map[string]any{"content": text}, nil)
	}
	for i, c := range calls {
		frame(map[string]any{"tool_calls": []map[string]any{{
			"index": i, "id": c.ID, "type": "function",
			"function": map[string]any{"name": c.Function.Name, "arguments": c.Function.Arguments},
		}}}, nil)
	}
	if u := usageMap(meta, text, s.usageWindow(model)); len(u) > 0 {
		if b, err := json.Marshal(map[string]any{
			"id": id, "object": "chat.completion.chunk", "created": created, "model": model,
			"choices": []map[string]any{}, "usage": u,
		}); err == nil {
			fmt.Fprintf(w, "data: %s\n\n", b)
		}
	}
	last := chunkOf(map[string]any{}, "tool_calls")
	if b, err := json.Marshal(last); err == nil {
		fmt.Fprintf(w, "data: %s\n\n", b)
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
	flusher.Flush()
}
