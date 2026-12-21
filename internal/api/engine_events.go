package api

import (
	"encoding/json"
	"strings"
)

// engineEventCompact 是从引擎 JSON 行里抽出的事实。
type engineEventCompact struct {
	Kind string // text / tool_use / tool_result / result / refused / error
	// InputTokens/OutputTokens/CacheReadTokens 来自 result 的 modelUsage（或
	// 顶层 usage 兜底）。引擎默认会把它们清零，只有进程带
	// QODER_EXPOSE_TOKEN_USAGE=1（engineEnv 强制注入）时才上报真值，
	// 调用方必须用 >0 判断，不能被 0 除或把 0 当真值。
	// 语义（实测 qodercli 1.1.71）：
	//   - InputTokens 含 CacheReadTokens（OpenAI prompt_tokens 口径），
	//   - 多轮自动续写时三者为各轮累加之和。
	InputTokens     int
	OutputTokens    int
	CacheReadTokens int
	Text            string
	ToolID          string
	Tool            string
	Args            string
	Result          string
	IsError         bool
	Ratio           float64
	// Credits / DurationMS / NumTurns 只在 result 事件上有效。
	// credits 是真实扣费（唯一可对账的成本口径）；Ratio 是末轮的
	// context_usage_ratio（多轮续写时不是累加值）。
	Credits    float64
	DurationMS int64
	NumTurns   int
}

// parseEngine 把一行引擎 JSON 拆成零到多个可下发事件。
//
// 返回切片而非单值，是因为一条 message 天然可能承载多个事实：
// assistant 可以同时有「铺垫文本 + 一个或多个 tool_use」，user 可以同时有多个
// tool_result。压成单事件会让其中一部分被静默丢弃（早期版本就丢了同条消息的
// 文本和第二个及以后的工具调用），因此这里按 content 数组顺序逐个产出。
//
// 思考块（thinking）不进正文，避免把推理过程当答案返回给客户端。
// resultProbe 是引擎 result / assistant / user 等事件的解析目标。
// 抽成命名类型是为了让 sumModelUsage 等处能复用同一个形状。
type resultProbe struct {
	Type      string `json:"type"`
	IsError   bool   `json:"is_error"`
	ErrorCode int    `json:"error_code"`
	Usage     struct {
		InputTokens              int     `json:"input_tokens"`
		OutputTokens             int     `json:"output_tokens"`
		CacheReadInputTokens     int     `json:"cache_read_input_tokens"`
		CacheCreationInputTokens int     `json:"cache_creation_input_tokens"`
		ContextRatio             float64 `json:"context_usage_ratio"`
	} `json:"usage"`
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
	TotalCredits float64 `json:"total_credits"`
	DurationMS   int64   `json:"duration_ms"`
	NumTurns     int     `json:"num_turns"`
	Message      struct {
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
	} `json:"message"`
}

func parseEngine(line []byte) []engineEventCompact {
	var probe resultProbe
	if json.Unmarshal(line, &probe) != nil {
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
			out = append(out, engineEventCompact{Kind: "text", Text: text.String()})
			text.Reset()
		}
		for _, c := range probe.Message.Content {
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
		return out
	case "user":
		var out []engineEventCompact
		for _, c := range probe.Message.Content {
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
		if probe.IsError {
			if probe.ErrorCode == 406 {
				return []engineEventCompact{{Kind: "refused"}}
			}
			return []engineEventCompact{{Kind: "error"}}
		}
		return []engineEventCompact{{
			Kind:            "result",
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

// sumModelUsage 汇总 modelUsage 里的输入/输出 token。
//
// 优先用 modelUsage（SDK 的 ModelUsage 按模型给出真实计数），顶层 usage
// 只是兜底——实测它恒为 0，真值只在 modelUsage 里。
//
// 我们的 /code 每请求都是新会话，因此会话累计值等于本轮用量。
func sumModelUsage(probe resultProbe, pick func(in, out int) int) int {
	if len(probe.ModelUsage) > 0 {
		var in, out int
		for _, m := range probe.ModelUsage {
			in += m.InputTokens
			out += m.OutputTokens
		}
		return pick(in, out)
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
		return n
	}
	return probe.Usage.CacheReadInputTokens
}
