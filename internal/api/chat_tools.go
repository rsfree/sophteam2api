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
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/rsfree/sophteam2api/internal/code"
	"github.com/rsfree/sophteam2api/internal/mcp"
	"github.com/rsfree/sophteam2api/internal/reqlog"
)

const (
	// 收集并行调用及紧邻的用量修正。没有用量时额外等待 assistant 收尾。
	toolCollectWindow = 120 * time.Millisecond
	toolUsageWait     = 1500 * time.Millisecond
	// toolSessionTTL 是挂起会话的空闲上限。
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
	Type     json.RawMessage `json:"type"`
	Function *openAIFunction `json:"function"`
	openAIFunction
}

// parseTools 把 OpenAI tools / 旧版 functions 转成 MCP 工具定义。
// parameters 与 MCP 的 inputSchema 同构。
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
		if len(t.Type) > 0 {
			var typ string
			if json.Unmarshal(t.Type, &typ) != nil || typ != "function" {
				return nil, fmt.Errorf("不支持的工具类型")
			}
		}
		fn := t.Function
		if fn == nil {
			fn = &t.openAIFunction
		}
		if len(fn.Parameters) > 0 && fn.Parameters[0] != '{' {
			return nil, fmt.Errorf("parameters 必须是 JSON 对象")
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
	var choice string
	return json.Unmarshal(raw, &choice) == nil && choice == "none"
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

// pairToolHistory 只把结果与它之前声明的调用配对。
func pairToolHistory(msgs []chatMessage) (map[*toolCall]bool, map[int]bool) {
	open := make(map[string]*toolCall)
	closed, paired := make(map[*toolCall]bool), make(map[int]bool)
	for i, m := range msgs {
		switch m.Role {
		case "assistant":
			for j := range m.ToolCalls {
				if id := strings.TrimSpace(m.ToolCalls[j].ID); id != "" {
					open[id] = &m.ToolCalls[j]
				}
			}
		case "tool", "function":
			id := strings.TrimSpace(m.ToolCallID)
			if tc := open[id]; tc != nil {
				closed[tc], paired[i] = true, true
				delete(open, id)
			}
		}
	}
	return closed, paired
}

// 先检查原始尾段，避免重复结果折叠成 user 后挡住有效回填。
func prepareToolTurn(req *chatRequest) (string, []chatMessage, error) {
	tail := lastToolMessages(req.Messages)
	var backfill []chatMessage
	seen := make(map[string]bool)
	invalid := false
	for _, m := range tail {
		id := strings.TrimSpace(m.ToolCallID)
		if id != "" && seen[id] {
			continue
		}
		seen[id] = true
		if id == "" || toolsPool.peek(id) == nil {
			// 已签发的调用不能因重放或过期而悄悄启动新进程。
			if strings.HasPrefix(id, toolIDPrefix) {
				return "", nil, fmt.Errorf("工具调用已失效")
			}
			invalid = true
			continue
		}
		m.ToolCallID = id
		backfill = append(backfill, m)
	}
	if len(backfill) > 0 {
		_, paired := pairToolHistory(req.Messages)
		for i, m := range req.Messages[:len(req.Messages)-len(tail)] {
			if (m.Role == "tool" || m.Role == "function") && !paired[i] {
				invalid = true
			}
		}
		if invalid {
			return "", nil, fmt.Errorf("不能混合孤儿结果和会话回填")
		}
		return "", backfill, nil
	}
	req.Messages, _ = foldOrphanToolResults(req.Messages)
	prompt, err := flattenMessages(req.Messages)
	return prompt, nil, err
}

func lastToolMessages(msgs []chatMessage) []chatMessage {
	i := len(msgs)
	for i > 0 && (msgs[i-1].Role == "tool" || msgs[i-1].Role == "function") {
		i--
	}
	return msgs[i:]
}

func foldOrphanToolResults(msgs []chatMessage) ([]chatMessage, int) {
	_, paired := pairToolHistory(msgs)
	seen := map[string]bool{}
	out := append([]chatMessage(nil), msgs...)
	folded := 0
	for i, m := range msgs {
		if m.Role != "tool" && m.Role != "function" {
			continue
		}
		id := strings.TrimSpace(m.ToolCallID)
		if paired[i] || (id != "" && !seen[id] && toolsPool.peek(id) != nil) {
			seen[id] = true
			continue
		}
		quoted, _ := json.Marshal(foldedToolResultText(contentText(m.Content)))
		out[i] = chatMessage{Role: "user", Content: quoted}
		folded++
	}
	return out, folded
}

const toolIDPrefix = "call_st_"

type toolSession struct {
	// mu 覆盖一次完整的 Respond + driveTurn。池锁只保护索引和 at。
	mu                      sync.Mutex
	sess                    *code.Session
	owner                   [sha256.Size]byte
	alias, display, workdir string
	mcpIDs                  map[string]json.RawMessage
	calls                   []toolCall
	at                      time.Time
	prior                   engineMeta
	pending                 int
	seenMessages            map[string]bool
	// base 是创建会话时的引擎请求；首轮被上游以「不支持思考参数」拒绝时用它去掉
	// 思考参数重建一次会话（静默成功，见 thinking.go）。
	base            code.Request
	thinkingRetried bool
}

type toolPool struct {
	mu   sync.Mutex
	byID map[string]*toolSession
}

var toolsPool = &toolPool{byID: map[string]*toolSession{}}

// put 在发布索引前保存原始 JSON-RPC ID，数字和字符串不做归一化。
func (p *toolPool) put(ts *toolSession, calls []mcp.Call) {
	p.mu.Lock()
	defer p.mu.Unlock()
	ts.at = time.Now()
	ts.calls = make([]toolCall, len(calls))
	ts.mcpIDs = make(map[string]json.RawMessage, len(calls))
	for i, c := range calls {
		id := toolIDPrefix + randToken(16)
		for p.byID[id] != nil {
			id = toolIDPrefix + randToken(16)
		}
		tc := &ts.calls[i]
		tc.ID, tc.Type = id, "function"
		tc.Function.Name, tc.Function.Arguments = c.Name, string(c.Arguments)
		ts.mcpIDs[id], p.byID[id] = c.ID, ts
	}
}

func (p *toolPool) peek(id string) *toolSession {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.byID[id]
}

// lockBatch 成功后由调用方解锁。等待会话锁时不占池锁，拿到锁后重新验证全部索引。
func (p *toolPool) lockBatch(batch []chatMessage, owner [sha256.Size]byte) *toolSession {
	if len(batch) == 0 {
		return nil
	}
	ts := p.peek(batch[0].ToolCallID)
	if ts == nil || ts.owner != owner {
		return nil
	}
	ts.mu.Lock()
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, m := range batch {
		id := m.ToolCallID
		if p.byID[id] != ts || ts.mcpIDs[id] == nil || time.Since(ts.at) >= toolSessionTTL {
			ts.mu.Unlock()
			return nil
		}
	}
	return ts
}

// consume 只在整批校验及请求策略检查通过后调用，此时 ts.mu 已锁定。
func (p *toolPool) consume(ts *toolSession, batch []chatMessage) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, m := range batch {
		delete(p.byID, m.ToolCallID)
	}
	ts.at = time.Now()
}

func (p *toolPool) release(ts *toolSession) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for id := range ts.mcpIDs {
		if p.byID[id] == ts {
			delete(p.byID, id)
		}
	}
}

func (p *toolPool) gc() int {
	p.mu.Lock()
	cutoff := time.Now().Add(-toolSessionTTL)
	dead := make(map[*toolSession]bool)
	for id, ts := range p.byID {
		if ts.at.After(cutoff) {
			continue
		}
		if _, checked := dead[ts]; !checked {
			dead[ts] = ts.mu.TryLock()
		}
		if dead[ts] {
			delete(p.byID, id)
		}
	}
	p.mu.Unlock()
	closed := 0
	for ts, locked := range dead {
		if locked {
			ts.sess.Close()
			ts.mu.Unlock()
			closed++
		}
	}
	return closed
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
	Text      string
	Reasoning string
	Calls     []mcp.Call
	Refused   bool
	Err       error
	// Engine 是本轮的用量与扣费。挂起（工具调用）轮没有 result 事件，
	// 取自 assistant 事件的 message.usage（单轮真值）；最终答复轮取自 result
	//（会话累计值，调用方需减去 prior 才是本次请求的增量）。
	Engine engineMeta
	// ToolUses 是本轮 assistant 事件里出现过的客户端工具调用（mcp__*）去重计数。
	// 与已交付的 Calls 数相减，就是同一条消息里尚未交付的并行调用数。
	ToolUses int
	// NoiseUnusable 表示本轮正文整段都是 MiniMax 工具调用泄漏、清洗后无可用内容。
	NoiseUnusable bool
	// Rejected 表示终态是上游拒绝请求（如模型不支持 --thinking disabled）。
	Rejected bool
	// Failure 是错误终态的原始事实（error_code / errors[]），供错误分布记录。
	Failure *engineEventCompact
}

// driveTurn 读到引擎终态或一批待回填调用。会话锁覆盖整个读取过程。
func (ts *toolSession) driveTurn(ctx context.Context, onText func(string)) *turnOutcome {
	sess := ts.sess
	out := &turnOutcome{}
	var b, rsn strings.Builder
	seenTools := make(map[string]bool)
	current := make(map[string]bool)
	if ts.seenMessages == nil {
		ts.seenMessages = make(map[string]bool)
	}
	defer func() {
		nr := sanitizeMiniMaxText(b.String())
		out.Text, out.Reasoning, out.ToolUses = nr.Text, rsn.String(), len(seenTools)
		out.NoiseUnusable = nr.Unusable
		for id := range current {
			ts.seenMessages[id] = true
		}
	}()

	var quiet, deadline <-chan time.Time
	calls, events := sess.Calls, sess.Events
	for {
		select {
		case <-ctx.Done():
			out.Err = ctx.Err()
			return out
		case call, ok := <-calls:
			if !ok {
				calls = nil
				continue
			}
			if len(out.Calls) == 0 {
				deadline = time.After(toolCollectWindow + toolUsageWait)
			}
			out.Calls = append(out.Calls, call)
			quiet = time.After(toolCollectWindow)
		case <-quiet:
			if out.Engine.sawUsage || ts.pending > 0 {
				return out
			}
			quiet = nil
		case <-deadline:
			return out
		case line, ok := <-events:
			if !ok {
				out.Err = <-sess.Errs
				if out.Err == nil {
					out.Err = fmt.Errorf("事件流提前结束")
				}
				return out
			}
			for _, ev := range parseEngine(line) {
				if ev.MessageID != "" {
					if ts.seenMessages[ev.MessageID] {
						continue
					}
					current[ev.MessageID] = true
				}
				switch ev.Kind {
				case "text":
					b.WriteString(ev.Text)
					if onText != nil {
						if text := stripMiniMaxNoise(ev.Text); text != "" {
							onText(text)
						}
					}
				case "thinking":
					rsn.WriteString(ev.Text)
				case "tool_use":
					if strings.HasPrefix(ev.Tool, "mcp__") {
						key := ev.ToolID
						if key == "" {
							key = ev.Tool + "\x00" + ev.Args
						}
						seenTools[key] = true
					}
				case "usage":
					// 同轮快照只取最后一条。继续收取静默窗口内的修正和并行调用。
					out.Engine = ev.meta()
					out.Engine.sawUsage = true
					if len(out.Calls) > 0 && ts.pending == 0 {
						quiet = time.After(toolCollectWindow)
					}
				case "refused", "error", "result":
					out.Calls = nil
					out.Engine = ev.meta()
					out.Refused = ev.Kind == "refused"
					out.Rejected = ev.Kind == "error" && ev.Rejected
					if ev.Kind != "result" {
						evc := ev
						out.Failure = &evc
					}
					if ev.Kind == "error" {
						out.Err = errEngine
					}
					return out
				}
			}
		}
	}
}

// resumeWithToolResults 调用时已经持有会话锁并验证了所有 ID。
func (s *Server) resumeWithToolResults(w http.ResponseWriter, r *http.Request, req chatRequest, ts *toolSession, batch []chatMessage, rec *reqlog.Entry) {
	toolsPool.consume(ts, batch)
	for _, m := range batch {
		id := m.ToolCallID
		if err := ts.sess.Respond(ts.mcpIDs[id], []string{contentText(m.Content)}, false); err != nil {
			toolsPool.release(ts)
			ts.sess.Close()
			s.chatMapEngineError(w, r, ts.display, err)
			return
		}
		delete(ts.mcpIDs, id)
	}
	if len(ts.mcpIDs) > 0 {
		// 同批仍有调用等回填，持锁等待引擎会阻塞其余请求。
		var remaining []toolCall
		for _, c := range ts.calls {
			if ts.mcpIDs[c.ID] != nil {
				remaining = append(remaining, c)
			}
		}
		s.writeToolTurnCalls(w, req.Stream, ts.display, "", "", remaining, engineMeta{accounted: true}, false)
		return
	}
	s.driveToolSession(w, r, req, ts, rec)
}

func (s *Server) driveToolSession(w http.ResponseWriter, r *http.Request, req chatRequest, ts *toolSession, rec *reqlog.Entry) {
	out := ts.driveTurn(r.Context(), nil)
	// 上游拒绝思考参数（如 --thinking disabled 不被该模型支持）：去掉思考参数重建
	// 一次会话静默重试，对客户端与普通成功响应一致（不报错、不泄漏错误文案）。
	if out.Failure != nil {
		s.noteCodeAttempt(r, ts.display, engineEventToErrEvent(*out.Failure, ts.display))
	}
	if out.Err == errEngine && out.Rejected && !ts.thinkingRetried && hasThinkingParams(ts.base) {
		ts.thinkingRetried = true
		s.markThinkingRejected(ts.alias)
		log.Printf("[chat] model=%s thinking params rejected by upstream; retrying tools turn without thinking", ts.alias)
		ts.sess.Close()
		ts.base.Thinking, ts.base.ThinkingBudget, ts.base.ReasoningEffort = "", 0, ""
		if sess, err := s.Code.RunSession(r.Context(), ts.base); err == nil {
			ts.sess = sess
			setRecAccount(rec, sess)
			out = ts.driveTurn(r.Context(), nil)
			if out.Failure != nil {
				s.noteCodeAttempt(r, ts.display, engineEventToErrEvent(*out.Failure, ts.display))
			}
		}
	}
	window := s.usageWindow(ts.alias)
	text, truncated := parseOutputLimits(&req).truncate(out.Text)
	if out.Err != nil || out.Refused || len(out.Calls) == 0 {
		ts.sess.Close()
		total := out.Engine
		prior := ts.prior
		// 终态前中断时可能只收到单轮 assistant 快照。
		if total.sawUsage {
			prior = engineMeta{}
		}
		// 缺失侧的估算来自本轮正文或末轮 ratio，不是会话累计值。
		if total.InputTokens == 0 {
			prior.InputTokens = 0
		}
		if total.OutputTokens == 0 {
			prior.OutputTokens = 0
		}
		meta := subtractUsage(total.withEstimates(out.Text, window), prior)
		meta.record(rec)
		if out.Err != nil {
			s.chatMapEngineError(w, r, ts.display, out.Err)
			return
		}
		if out.Refused {
			writePublicError(w, http.StatusBadRequest, "invalid_request_error", "content_filter", msgFilter)
			return
		}
		if out.NoiseUnusable {
			log.Printf("[chat] model=%s minimax_noise_dropped tools", ts.display)
			s.chatMapEngineError(w, r, ts.display, errNoise)
			return
		}
		s.writeToolTurnText(w, req.Stream, ts.display, text, out.Reasoning, meta, truncated)
		return
	}

	toolsPool.put(ts, out.Calls)
	meta := engineMeta{accounted: true}
	if ts.pending == 0 {
		meta = out.Engine.withEstimates(out.Text+toolCallsEmitted(ts.calls), window)
		ts.prior = addUsage(ts.prior, meta)
	}
	ts.pending = max(0, ts.pending+out.ToolUses-len(ts.calls))
	meta.record(rec)
	s.writeToolTurnCalls(w, req.Stream, ts.display, text, out.Reasoning, ts.calls, meta, truncated)
}

// ── 输出 ──────────────────────────────────────────────────

// toolReplyUsage 构造工具路径响应的 usage：
//   - 有引擎真值（assistant usage / result）时用真值（含 cached_tokens 明细）；
//   - 被 max_tokens / stop 截断时把 completion_tokens 夹到截断后实际下发内容
//     （正文 + 工具调用参数）的估算值，与普通路径的 clamp 语义一致。
func toolReplyUsage(meta engineMeta, text, extra string, window float64, truncated bool) map[string]any {
	u := usageMap(meta, text+extra, window)
	if truncated {
		clampTruncatedUsage(u, text+extra)
	}
	return u
}

// toolCallsEmitted 拼接工具调用的名字与参数，供截断估算 completion_tokens 时计入
// 客户端实际收到的内容（函数名 + JSON 参数同样消耗输出 token）。
func toolCallsEmitted(calls []toolCall) string {
	var b strings.Builder
	for _, c := range calls {
		b.WriteString(c.Function.Name)
		b.WriteString(c.Function.Arguments)
	}
	return b.String()
}

func maxInt0(v int) int {
	if v < 0 {
		return 0
	}
	return v
}

// subtractUsage 用 result 的会话累计用量减去挂起前已上报的累计值，得到本次 HTTP
// 请求的增量。工具会话跨多次请求，直接下发累计值会让同一批 token 重复计数。
func subtractUsage(total, prior engineMeta) engineMeta {
	out := total
	out.InputTokens = maxInt0(total.InputTokens - prior.InputTokens)
	out.OutputTokens = maxInt0(total.OutputTokens - prior.OutputTokens)
	out.CacheReadTokens = maxInt0(total.CacheReadTokens - prior.CacheReadTokens)
	out.Credits = total.Credits - prior.Credits
	if out.Credits < 0 {
		out.Credits = 0
	}
	return out
}

// addUsage 累加挂起轮的真值或补估值，供最终累计用量扣减。
func addUsage(a, b engineMeta) engineMeta {
	out := a
	out.InputTokens = a.InputTokens + b.InputTokens
	out.OutputTokens = a.OutputTokens + b.OutputTokens
	out.CacheReadTokens = a.CacheReadTokens + b.CacheReadTokens
	out.Credits = a.Credits + b.Credits
	if b.Ratio > 0 {
		out.Ratio = b.Ratio
	}
	return out
}

func (s *Server) writeToolTurnText(w http.ResponseWriter, stream bool, model, text, reasoning string, meta engineMeta, truncated bool) {
	usage := toolReplyUsage(meta, text, "", s.usageWindow(model), truncated)
	finish := finishReason(truncated)
	if !stream {
		msg := map[string]any{"role": "assistant", "content": text}
		// 思考过程与普通路径同口径：按 DeepSeek 约定放 reasoning_content，空则不带。
		if r := strings.TrimSpace(reasoning); r != "" {
			msg["reasoning_content"] = r
		}
		resp := map[string]any{
			"id": "chatcmpl-" + randToken(12), "object": "chat.completion", "created": time.Now().Unix(),
			"model": model,
			"choices": []map[string]any{{
				"index":         0,
				"message":       msg,
				"finish_reason": finish,
			}},
			"usage": usage,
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
	if r := strings.TrimSpace(reasoning); r != "" {
		frame(map[string]any{"reasoning_content": r}, nil)
	}
	if text != "" {
		frame(map[string]any{"content": text}, nil)
	}
	// finish 后补标准 usage chunk。
	frame(map[string]any{}, finish)
	if b, err := json.Marshal(map[string]any{
		"id": id, "object": "chat.completion.chunk", "created": created, "model": model,
		"choices": []map[string]any{}, "usage": usage,
	}); err == nil {
		fmt.Fprintf(w, "data: %s\n\n", b)
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
	flusher.Flush()
}

func (s *Server) writeToolTurnCalls(w http.ResponseWriter, stream bool, model, text, reasoning string, calls []toolCall, meta engineMeta, truncated bool) {
	usage := toolReplyUsage(meta, text, toolCallsEmitted(calls), s.usageWindow(model), truncated)
	if !stream {
		msg := map[string]any{"role": "assistant", "content": text}
		if r := strings.TrimSpace(reasoning); r != "" {
			msg["reasoning_content"] = r
		}
		msg["tool_calls"] = calls
		resp := map[string]any{
			"id": "chatcmpl-" + randToken(12), "object": "chat.completion", "created": time.Now().Unix(),
			"model": model,
			"choices": []map[string]any{{
				"index":   0,
				"message": msg,
				// 调用完整可执行：前导文本按 limits 截断，但 finish_reason 仍为 tool_calls，
				// 否则客户端会丢弃 tool_calls 导致挂起的会话无法续跑。
				"finish_reason": "tool_calls",
			}},
			"usage": usage,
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
	if r := strings.TrimSpace(reasoning); r != "" {
		frame(map[string]any{"reasoning_content": r}, nil)
	}
	if text != "" {
		frame(map[string]any{"content": text}, nil)
	}
	for i, c := range calls {
		frame(map[string]any{"tool_calls": []map[string]any{{
			"index": i, "id": c.ID, "type": "function",
			"function": map[string]any{"name": c.Function.Name, "arguments": c.Function.Arguments},
		}}}, nil)
	}
	frame(map[string]any{}, "tool_calls")
	if b, err := json.Marshal(map[string]any{
		"id": id, "object": "chat.completion.chunk", "created": created, "model": model,
		"choices": []map[string]any{}, "usage": usage,
	}); err == nil {
		fmt.Fprintf(w, "data: %s\n\n", b)
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
	flusher.Flush()
}
