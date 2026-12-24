package api

import (
	"encoding/json"
	"strings"
)

// engineEventCompact 是从引擎 JSON 行里抽出的事实。
type engineEventCompact struct {
	Kind string // text / thinking / tool_use / tool_result / usage / result / refused / error
	// InputTokens/OutputTokens/CacheReadTokens 来自 result 的 modelUsage（或
	// 顶层 usage 兜底），或来自 assistant 事件 message.usage（单条模型回复的
	// 真实用量）。引擎默认会把它们清零，只有进程带
	// QODER_EXPOSE_TOKEN_USAGE=1（engineEnv 强制注入）时才上报真值，
	// 调用方必须用 >0 判断，不能被 0 除或把 0 当真值。
	// 语义（实测 qodercli 1.1.71）：
	//   - InputTokens 含 CacheReadTokens（OpenAI prompt_tokens 口径），
	//   - result 事件里三者为整个会话各轮累加之和（工具会话跨多轮）；
	//   - assistant 事件里三者只属于该条模型回复。
	InputTokens     int
	OutputTokens    int
	CacheReadTokens int
	MessageID       string
	Text            string
	ToolID          string
	Tool            string
	Args            string
	Result          string
	IsError         bool
	Ratio           float64
	// Credits / DurationMS / NumTurns：credits 在 result 上是会话总扣费，
	// 在 assistant 的 usage 事件上是该条模型回复的扣费；DurationMS / NumTurns
	// 只在 result 事件上有效。Ratio 是末轮的 context_usage_ratio
	//（多轮续写时不是累加值）。
	Credits    float64
	DurationMS int64
	NumTurns   int
	// Rejected 表示 error 终态是「上游拒绝该请求」（error_code=500 +
	// "The model service rejected this request."，实测出现在模型不支持
	// --thinking disabled 时）。调用方据此去掉思考参数静默重试。
	Rejected bool
	// ErrorCode / Errors 是错误终态（result is_error）的原始错误事实：
	// 引擎 error_code 与 errors[] 文案，供错误分布记录「上游原始错误」。
	ErrorCode int
	Errors    []string
}

// usageProbe 是 usage / message.usage 的共同形状。
// 注意 assistant 事件的 message.usage 额外带 credits（该条模型回复的扣费），
// result 的顶层 usage 没有（总扣费在 total_credits）。
type usageProbe struct {
	InputTokens              int     `json:"input_tokens"`
	OutputTokens             int     `json:"output_tokens"`
	CacheReadInputTokens     int     `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int     `json:"cache_creation_input_tokens"`
	ContextRatio             float64 `json:"context_usage_ratio"`
	Credits                  float64 `json:"credits"`
}

// resultProbe 是引擎 result / assistant / user 等事件的解析目标。
// 抽成命名类型是为了让 sumModelUsage 等处能复用同一个形状。
type resultProbe struct {
	Type      string `json:"type"`
	IsError   bool   `json:"is_error"`
	ErrorCode int    `json:"error_code"`
	// Errors 是错误终态的错误文案数组；上游拒绝请求时可据此识别（见 Rejected）。
	Errors []string   `json:"errors"`
	Usage  usageProbe `json:"usage"`
	// modelUsage 是按模型聚合的用量（SDK 的 ModelUsage）。开启
	// QODER_EXPOSE_TOKEN_USAGE=1 后它与顶层 usage 同源同值；优先取它，
	// 缺失时回退顶层 usage。
	ModelUsage map[string]struct {
		InputTokens              int     `json:"inputTokens"`
		OutputTokens             int     `json:"outputTokens"`
		CacheReadInputTokens     int     `json:"cacheReadInputTokens"`
		CacheCreationInputTokens int     `json:"cacheCreationInputTokens"`
		CostUSD                  float64 `json:"costUSD"`
	} `json:"modelUsage"`
	TotalCredits float64         `json:"total_credits"`
	DurationMS   int64           `json:"duration_ms"`
	NumTurns     int             `json:"num_turns"`
	Message      json.RawMessage `json:"message"`
}

type messageProbe struct {
	// assistant 事件带 message.usage（真实 token + ratio + 该条回复 credits）。
	// 首条同 id 的流式 assistant 事件（只有 text）usage 全 0，跳过。
	ID      string     `json:"id"`
	Usage   usageProbe `json:"usage"`
	Content []struct {
		Type      string          `json:"type"`
		Text      string          `json:"text"`
		Thinking  string          `json:"thinking"`
		ID        string          `json:"id"`
		Name      string          `json:"name"`
		Input     json.RawMessage `json:"input"`
		ToolUseID string          `json:"tool_use_id"`
		Content   json.RawMessage `json:"content"`
		IsError   bool            `json:"is_error"`
	} `json:"content"`
}

// parseEngine 把一行引擎 JSON 拆成零到多个可下发事件。
//
// 返回切片而非单值，是因为一条 message 天然可能承载多个事实：
// assistant 可以同时有「铺垫文本 + 一个或多个 tool_use」，user 可以同时有多个
// tool_result。压成单事件会让其中一部分被静默丢弃（早期版本就丢了同条消息的
// 文本和第二个及以后的工具调用），因此这里按 content 数组顺序逐个产出。
//
// 思考块（thinking）不进正文，避免把推理过程当答案返回给客户端。
// assistant 的 message.usage 产出 Kind=usage 的事件（真实 token / credits），
// 工具挂起轮靠它拿到本轮用量。
func parseEngine(line []byte) []engineEventCompact {
	var probe resultProbe
	if json.Unmarshal(line, &probe) != nil {
		return nil
	}
	// 错误终态的 message 可以是字符串，不能让它遮蔽 result 的计数。
	var message messageProbe
	if (probe.Type == "assistant" || probe.Type == "user") && json.Unmarshal(probe.Message, &message) != nil {
		return nil
	}
	switch probe.Type {
	case "assistant":
		var out []engineEventCompact
		var text strings.Builder
		flushText := func() {
			if text.Len() == 0 {
				return
			}
			// 引擎在上游拒绝/空响应等错误时会先发一条 synthetic assistant 文本通知，
			// 随后紧跟 is_error 的 result。通知不是模型正文：当成正文下发会让流式
			// 先吐出错误文案再报 stream_interrupted（非流式则被 502 吞掉）。
			if !isEngineErrorNotice(text.String()) {
				out = append(out, engineEventCompact{Kind: "text", Text: text.String()})
			}
			text.Reset()
		}
		for _, c := range message.Content {
			switch c.Type {
			case "thinking":
				// 推理过程单独成事件，由上层决定映射成 reasoning_content
				// 还是丢弃（此前一律丢弃，客户端拿不到思考）。
				flushText()
				if t := strings.TrimSpace(c.Thinking); t != "" {
					out = append(out, engineEventCompact{Kind: "thinking", Text: t})
				}
			case "text":
				text.WriteString(c.Text)
			case "tool_use":
				// 文字在前、调用在后：先冲掉铺垫文本，再下发工具调用，
				// 顺序与 content 数组一致。
				flushText()
				args := string(c.Input)
				if args == "" || args == "null" {
					args = "{}"
				}
				out = append(out, engineEventCompact{
					Kind:   "tool_use",
					ToolID: c.ID,
					Tool:   c.Name,
					Args:   args,
				})
			}
		}
		flushText()
		// assistant 的 message.usage 是该条模型回复的真实用量：引擎在发起工具调用
		// 挂起（没有 result 事件）时，这是唯一能拿到的本轮 token 与扣费来源；
		// 最终答复时随后到达的 result 事件会用会话累计值覆盖它。
		if u := message.Usage; u.InputTokens > 0 || u.OutputTokens > 0 || u.CacheReadInputTokens > 0 || u.ContextRatio > 0 || u.Credits > 0 {
			out = append(out, engineEventCompact{
				Kind:            "usage",
				InputTokens:     u.InputTokens,
				OutputTokens:    u.OutputTokens,
				CacheReadTokens: u.CacheReadInputTokens,
				Ratio:           u.ContextRatio,
				Credits:         u.Credits,
			})
		}
		for i := range out {
			out[i].MessageID = message.ID
		}
		return out
	case "user":
		var out []engineEventCompact
		for _, c := range message.Content {
			if c.Type == "tool_result" {
				out = append(out, engineEventCompact{
					Kind:    "tool_result",
					ToolID:  c.ToolUseID,
					Result:  rawText(c.Content),
					IsError: c.IsError,
				})
			}
		}
		return out
	case "result":
		kind := "result"
		rejected := false
		if probe.IsError {
			kind = "error"
			if probe.ErrorCode == 406 {
				kind = "refused"
			}
			rejected = isUpstreamRejection(probe)
		}
		return []engineEventCompact{{
			Kind:            kind,
			Rejected:        rejected,
			ErrorCode:       probe.ErrorCode,
			Errors:          probe.Errors,
			Ratio:           probe.Usage.ContextRatio,
			Credits:         probe.TotalCredits,
			DurationMS:      probe.DurationMS,
			NumTurns:        probe.NumTurns,
			InputTokens:     sumModelUsage(probe, func(m int, c int) int { return m }),
			OutputTokens:    sumModelUsage(probe, func(m int, c int) int { return c }),
			CacheReadTokens: sumCacheReadTokens(probe),
		}}
	}
	return nil
}

// engineRejectedNotice 是上游拒绝请求时的固定错误文案（实测 MiniMax-M4 /
// MiniMax-M3.1-Flash / GLM-5.4 / Sonus / Cantus 在 --thinking disabled 时返回）。
const engineRejectedNotice = "The model service rejected this request."

// engineErrorNotices 是引擎（qodercli 1.1.71）在 is_error 终态前作为 assistant
// 文本下发的固定通知文案前缀。命中时 parseEngine 不把它当正文事件。
var engineErrorNotices = []string{
	engineRejectedNotice,
	"The model reached its output token limit",
	"The model returned an empty response",
	"The model service returned an invalid response",
	"The model finished its reasoning but returned no answer or tool call",
}

// isUpstreamRejection 判断 result 是否为上游拒绝请求的终态。
func isUpstreamRejection(probe resultProbe) bool {
	if !probe.IsError || probe.ErrorCode != 500 {
		return false
	}
	for _, msg := range probe.Errors {
		if strings.HasPrefix(strings.TrimSpace(msg), engineRejectedNotice) {
			return true
		}
	}
	return false
}

// isEngineErrorNotice 判断文本是否为引擎的错误通知（而非模型正文）。
func isEngineErrorNotice(s string) bool {
	t := strings.TrimSpace(s)
	for _, notice := range engineErrorNotices {
		if strings.HasPrefix(t, notice) {
			return true
		}
	}
	return false
}

func rawText(raw json.RawMessage) string {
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
			b.WriteString(p.Text)
		}
		return b.String()
	}
	return ""
}

// modelUsage 中无有效计数的字段回退到顶层 usage。
func sumModelUsage(probe resultProbe, pick func(in, out int) int) int {
	var in, out int
	for _, m := range probe.ModelUsage {
		in += m.InputTokens
		out += m.OutputTokens
	}
	if n := pick(in, out); n > 0 {
		return n
	}
	return pick(probe.Usage.InputTokens, probe.Usage.OutputTokens)
}

// sumCacheReadTokens 汇总缓存命中的输入 token（modelUsage 优先，顶层 usage 兜底）。
// 它是 InputTokens 的子集（OpenAI prompt_tokens_details.cached_tokens 口径）。
func sumCacheReadTokens(probe resultProbe) int {
	if len(probe.ModelUsage) > 0 {
		var n int
		for _, m := range probe.ModelUsage {
			n += m.CacheReadInputTokens
		}
		if n > 0 {
			return n
		}
	}
	return probe.Usage.CacheReadInputTokens
}

func (ev engineEventCompact) meta() engineMeta {
	return engineMeta{
		Credits: ev.Credits, NumTurns: ev.NumTurns, DurationMS: ev.DurationMS, Ratio: ev.Ratio,
		InputTokens: ev.InputTokens, OutputTokens: ev.OutputTokens, CacheReadTokens: ev.CacheReadTokens,
	}
}
