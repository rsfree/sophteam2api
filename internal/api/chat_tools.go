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
	"github.com/rsfree/sophteam2api/internal/reqlog"
)

const (
	// toolCollectWindow 收并行工具调用的静默窗口。
	// 引擎在等回填时不会再发事件，所以窗口结束后可以安全返回。
	toolCollectWindow = 120 * time.Millisecond
	// toolUsageWait 是挂起前等待本轮 assistant 收尾事件（含 message.usage）的上限。
	// 实测引擎先发 tools/call 控制请求，~200–300ms 后才输出带 usage 的 assistant
	// 事件；不等待就会让首轮响应的 usage / credits 全为 0。仅作兜底，收到即返回。
	toolUsageWait = 1500 * time.Millisecond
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
	// prior 是挂起前已上报给客户端的累计用量（会话累计口径）。
	// 引擎 result.usage 是整个会话的累计值，续跑时减去它才得到本次 HTTP 请求的增量，
	// 否则同一批 token 会在多轮响应里重复计数。
	prior engineMeta
	// pending 是同一条 assistant 消息里已声明、但引擎尚未交付的并行工具调用数。
	// 引擎把多个 tool_use 依次交付（上一个回填后才发下一个 control_request），
	// 后续交付没有新的模型推理、没有新的 usage 事件，不能按"新的一轮"去等用量。
	pending int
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
}

// driveTurn 读到「引擎给出最终结果」或「引擎发起工具调用」为止。
// onText 非空时逐段下发正文（流式用）。
func driveTurn(ctx context.Context, sess *code.Session, onText func(string), pendingParallel int) *turnOutcome {
	var b strings.Builder
	var rsn strings.Builder
	var meta engineMeta
	seenTools := map[string]struct{}{}
	emit := func(t string) {
		b.WriteString(t)
		if onText != nil {
			onText(t)
		}
	}
	think := func(t string) { rsn.WriteString(t) }
	for {
		// 先非阻塞地把已到达的事件消费掉：事件流是有序的（正文先于工具调用），
		// 而 select 在多通道就绪时随机选择，直接双通道 select 会丢掉挂起前的正文。
		select {
		case line, ok := <-sess.Events:
			if !ok {
				out := finishOnEOF(b.String(), sess, meta)
				out.Reasoning = rsn.String()
				return out
			}
			if kind, err := applyEvents(line, emit, think, seenTools, &meta); kind != turnNone {
				out := &turnOutcome{Text: b.String(), Reasoning: rsn.String(), Err: err, Engine: meta}
				out.Refused = kind == turnRefused
				return out
			}
			continue
		default:
		}

		select {
		case <-ctx.Done():
			return &turnOutcome{Text: b.String(), Reasoning: rsn.String(), Err: ctx.Err()}

		case call, ok := <-sess.Calls:
			if !ok {
				return &turnOutcome{Text: b.String(), Reasoning: rsn.String(), Err: fmt.Errorf("会话已结束")}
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
					return &turnOutcome{Text: b.String(), Reasoning: rsn.String(), Calls: calls, Err: ctx.Err()}
				}
			}
			// 引擎先发 tools/call，再输出本轮 assistant 的收尾事件（前导文本、
			// 思考、message.usage）。挂起前等 usage 到达，避免首轮 usage/credits 为 0。
			// 例外：pendingParallel>0 说明这是同一条 assistant 消息里排队中的并行调用，
			// 引擎不会再有新的 usage 事件（该消息的用量已随首个调用报过），直接交付。
			if !meta.sawUsage && pendingParallel <= 0 {
				wait := time.NewTimer(toolUsageWait)
			waitLoop:
				for {
					select {
					case <-ctx.Done():
						wait.Stop()
						return &turnOutcome{Text: b.String(), Reasoning: rsn.String(), Calls: calls, Engine: meta, Err: ctx.Err()}
					case <-wait.C:
						break waitLoop
					case line, ok := <-sess.Events:
						if !ok {
							break waitLoop
						}
						if kind, err := applyEvents(line, emit, think, seenTools, &meta); kind != turnNone {
							wait.Stop()
							out := &turnOutcome{Text: b.String(), Reasoning: rsn.String(), Calls: calls, Engine: meta, Err: err}
							out.Refused = kind == turnRefused
							return out
						}
						if meta.sawUsage {
							break waitLoop
						}
					}
				}
				wait.Stop()
			}
			return &turnOutcome{Text: b.String(), Reasoning: rsn.String(), Calls: calls, Engine: meta, ToolUses: len(seenTools)}

		case line, ok := <-sess.Events:
			if !ok {
				out := finishOnEOF(b.String(), sess, meta)
				out.Reasoning = rsn.String()
				return out
			}
			if kind, err := applyEvents(line, emit, think, seenTools, &meta); kind != turnNone {
				out := &turnOutcome{Text: b.String(), Reasoning: rsn.String(), Err: err, Engine: meta}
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
func applyEvents(line []byte, emit func(string), think func(string), seenTools map[string]struct{}, meta *engineMeta) (turnEnd, error) {
	for _, ev := range parseEngine(line) {
		switch ev.Kind {
		case "text":
			emit(ev.Text)
		case "thinking":
			if think != nil {
				think(ev.Text)
			}
		case "tool_use":
			// 只统计客户端工具（mcp__<server>__<tool>）：引擎内置工具不会被交付给
			// 客户端，计进来会让「待交付并行调用数」漂移。
			if seenTools != nil && strings.HasPrefix(ev.Tool, "mcp__") {
				key := ev.ToolID
				if key == "" {
					key = ev.Tool + "\x00" + ev.Args
				}
				seenTools[key] = struct{}{}
			}
		case "usage":
			// assistant 的 message.usage：单条模型回复的真实用量与扣费。
			// 工具挂起轮没有 result 事件，靠它拿到本轮的 token / credits；
			// 最终答复轮的 result 会随后用会话累计值覆盖。
			if meta != nil {
				meta.InputTokens = ev.InputTokens
				meta.OutputTokens = ev.OutputTokens
				meta.CacheReadTokens = ev.CacheReadTokens
				meta.Ratio = ev.Ratio
				if ev.Credits > 0 {
					meta.Credits = ev.Credits
				}
				meta.sawUsage = true
			}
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
// rec 用于回填请求日志（token / credits）；工具路径不在普通路径上，必须显式传入。
func (s *Server) chatWithTools(w http.ResponseWriter, r *http.Request, req chatRequest, model, prompt string, tools []mcp.Tool, rec *reqlog.Entry) {
	ctx := r.Context()

	// 回填轮：按 tool_call_id 找回会话并写入结果。
	if backfill := lastToolMessages(req.Messages); len(backfill) > 0 {
		s.resumeWithToolResults(w, r, req, model, backfill, rec)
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

	out := driveTurn(ctx, sess, nil, 0)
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
	limits := parseOutputLimits(&req)
	if len(out.Calls) == 0 {
		sess.Close()
		text, truncated := limits.truncate(out.Text)
		usage := toolReplyUsage(out.Engine, text, "", s.usageWindow(model), truncated)
		recordToolUsage(rec, out.Engine, usage)
		s.writeToolTurnText(w, req.Stream, model, text, out.Reasoning, out.Engine, truncated)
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
	// 挂起前的用量记入 prior，续跑时从 result 的会话累计值里减掉。
	// pending 记录同一条 assistant 消息里还没交付的并行调用数（引擎逐个交付）。
	pending := out.ToolUses - len(calls)
	if pending < 0 {
		pending = 0
	}
	toolsPool.put(ids, &toolSession{sess: sess, prior: out.Engine, pending: pending}, idMap)

	text, truncated := limits.truncate(out.Text)
	usage := toolReplyUsage(out.Engine, text, toolCallsEmitted(calls), s.usageWindow(model), truncated)
	recordToolUsage(rec, out.Engine, usage)
	s.writeToolTurnCalls(w, req.Stream, model, text, out.Reasoning, calls, out.Engine, truncated)
}

// resumeWithToolResults 把客户端的工具结果回填给挂起的会话。
func (s *Server) resumeWithToolResults(w http.ResponseWriter, r *http.Request, req chatRequest, model string, backfill []chatMessage, rec *reqlog.Entry) {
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

	out := driveTurn(ctx, first.sess, nil, first.pending)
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
	prior := first.prior
	limits := parseOutputLimits(&req)
	if len(out.Calls) == 0 {
		first.sess.Close()
		// result.usage 是会话累计值；减掉挂起前已上报的部分，只报本次请求的增量。
		turnMeta := subtractUsage(out.Engine, prior)
		text, truncated := limits.truncate(out.Text)
		usage := toolReplyUsage(turnMeta, text, "", s.usageWindow(model), truncated)
		recordToolUsage(rec, turnMeta, usage)
		s.writeToolTurnText(w, req.Stream, model, text, out.Reasoning, turnMeta, truncated)
		return
	}

	// 又一轮工具调用：本轮没有 result，out.Engine 是 assistant 的单轮真值，
	// 直接叠加进 prior 供下一次续跑扣减。
	turnMeta := out.Engine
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
	nextPending := first.pending - len(calls) + out.ToolUses
	if nextPending < 0 {
		nextPending = 0
	}
	toolsPool.put(ids, &toolSession{sess: first.sess, prior: addUsage(prior, turnMeta), pending: nextPending}, idMap)
	text, truncated := limits.truncate(out.Text)
	usage := toolReplyUsage(turnMeta, text, toolCallsEmitted(calls), s.usageWindow(model), truncated)
	recordToolUsage(rec, turnMeta, usage)
	s.writeToolTurnCalls(w, req.Stream, model, text, out.Reasoning, calls, turnMeta, truncated)
	_ = firstID
}

// ── 输出 ──────────────────────────────────────────────────

// toolReplyUsage 构造工具路径响应的 usage：
//   - 有引擎真值（assistant usage / result）时用真值（含 cached_tokens 明细）；
//   - 被 max_tokens / stop 截断时把 completion_tokens 夹到截断后实际下发内容
//     （正文 + 工具调用参数）的估算值，与普通路径的 clamp 语义一致。
func toolReplyUsage(meta engineMeta, text, extra string, window float64, truncated bool) map[string]any {
	u := usageMap(meta, text, window)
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

// recordToolUsage 把工具路径的真实用量回填到请求日志。
// 普通路径走 rec 的字段赋值；工具路径原先直接 return 导致 pt/ct/credits 恒 0。
func recordToolUsage(rec *reqlog.Entry, meta engineMeta, usage map[string]any) {
	if rec == nil {
		return
	}
	rec.Credits = meta.Credits
	rec.PromptTokens = intOf(usage["prompt_tokens"])
	rec.OutputTokens = intOf(usage["completion_tokens"])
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

// addUsage 累加多轮挂起轮的用量（assistant 单轮真值），作为下一轮续跑的 prior。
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
	// 流式末帧前补标准 usage chunk，与普通路径一致。
	if b, err := json.Marshal(map[string]any{
		"id": id, "object": "chat.completion.chunk", "created": created, "model": model,
		"choices": []map[string]any{}, "usage": usage,
	}); err == nil {
		fmt.Fprintf(w, "data: %s\n\n", b)
	}
	last := chunkOf(map[string]any{}, finish)
	if b, err := json.Marshal(last); err == nil {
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
	if b, err := json.Marshal(map[string]any{
		"id": id, "object": "chat.completion.chunk", "created": created, "model": model,
		"choices": []map[string]any{}, "usage": usage,
	}); err == nil {
		fmt.Fprintf(w, "data: %s\n\n", b)
	}
	last := chunkOf(map[string]any{}, "tool_calls")
	if b, err := json.Marshal(last); err == nil {
		fmt.Fprintf(w, "data: %s\n\n", b)
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
	flusher.Flush()
}
