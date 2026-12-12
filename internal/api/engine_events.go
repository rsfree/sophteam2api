package api

import (
	"encoding/json"
	"strings"
)

// engineEventCompact 是从引擎 JSON 行里抽出的事实。
type engineEventCompact struct {
	Kind string // text / tool_use / tool_result / result / refused / error
	// InputTokens/OutputTokens 来自 result.usage。引擎是否真的填充未知，
	// 调用方必须用 >0 判断，不能假使有值。
	InputTokens  int
	OutputTokens int
	Text         string
	ToolID       string
	Tool         string
	Args         string
	Result       string
	IsError      bool
	Ratio        float64
	// Credits / DurationMS / NumTurns 只在 result 事件上有效。
	// 引擎不回报 token（input/output 恒 0），但会给出真实扣费 credits，
	// 这是唯一可对账的成本口径，必须透出而不是只写日志。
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
func parseEngine(line []byte) []engineEventCompact {
	var probe struct {
		Type      string `json:"type"`
		IsError   bool   `json:"is_error"`
		ErrorCode int    `json:"error_code"`
		Usage     struct {
			InputTokens  int     `json:"input_tokens"`
			OutputTokens int     `json:"output_tokens"`
			ContextRatio float64 `json:"context_usage_ratio"`
		} `json:"usage"`
		TotalCredits float64 `json:"total_credits"`
		DurationMS   int64   `json:"duration_ms"`
		NumTurns     int     `json:"num_turns"`
		Message      struct {
			Content []struct {
				Type      string          `json:"type"`
				Text      string          `json:"text"`
				ID        string          `json:"id"`
				Name      string          `json:"name"`
				Input     json.RawMessage `json:"input"`
				ToolUseID string          `json:"tool_use_id"`
				Content   json.RawMessage `json:"content"`
				IsError   bool            `json:"is_error"`
			} `json:"content"`
		} `json:"message"`
	}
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
			Kind:         "result",
			Ratio:        probe.Usage.ContextRatio,
			Credits:      probe.TotalCredits,
			DurationMS:   probe.DurationMS,
			NumTurns:     probe.NumTurns,
			InputTokens:  probe.Usage.InputTokens,
			OutputTokens: probe.Usage.OutputTokens,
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
