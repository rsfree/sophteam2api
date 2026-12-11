package api

import (
	"encoding/json"
	"math"
	"strings"
)

// engineEventCompact 是从引擎 JSON 行里抽出的事实。
type engineEventCompact struct {
	Kind    string // text / tool_use / tool_result / result / refused / error
	Text    string
	ToolID  string
	Tool    string
	Args    string
	Result  string
	IsError bool
	Usage   engineUsage
	Ratio   float64
}

type engineUsage struct {
	PromptTokens     int
	CompletionTokens int
}

// parseEngine 只认四种事实：assistant 文本、tool_use、tool_result、result。
// 思考块（thinking）不进正文，避免把推理过程当答案返回给客户端。
func parseEngine(line []byte) engineEventCompact {
	var probe struct {
		Type      string `json:"type"`
		IsError   bool   `json:"is_error"`
		ErrorCode int    `json:"error_code"`
		Usage     struct {
			InputTokens  int     `json:"input_tokens"`
			OutputTokens int     `json:"output_tokens"`
			ContextRatio float64 `json:"context_usage_ratio"`
		} `json:"usage"`
		Message struct {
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
		return engineEventCompact{}
	}
	switch probe.Type {
	case "assistant":
		var text strings.Builder
		var ev engineEventCompact
		for _, c := range probe.Message.Content {
			switch c.Type {
			case "text":
				text.WriteString(c.Text)
			case "tool_use":
				ev.Kind = "tool_use"
				ev.ToolID = c.ID
				ev.Tool = c.Name
				ev.Args = string(c.Input)
				if ev.Args == "" || ev.Args == "null" {
					ev.Args = "{}"
				}
			}
		}
		if ev.Kind == "" && text.Len() > 0 {
			ev.Kind = "text"
			ev.Text = text.String()
		}
		return ev
	case "user":
		for _, c := range probe.Message.Content {
			if c.Type == "tool_result" {
				return engineEventCompact{
					Kind:    "tool_result",
					ToolID:  c.ToolUseID,
					Result:  rawText(c.Content),
					IsError: c.IsError,
				}
			}
		}
	case "result":
		if probe.IsError {
			if probe.ErrorCode == 406 {
				return engineEventCompact{Kind: "refused"}
			}
			return engineEventCompact{Kind: "error"}
		}
		return engineEventCompact{Kind: "result", Ratio: probe.Usage.ContextRatio}
	}
	return engineEventCompact{}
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

// tokenEstimate 引擎不回报 token，只给 credits 与 context_usage_ratio。
// 有 ratio 时用 ratio × 上下文窗口推总 token，再按字符比例拆分；
// 否则退回字符估算（约 1.6 字符/token）。返回值明确是估算。
const maxEstimatedTokens = 200000

func tokenEstimate(prompt, completion string, ratio float64) engineUsage {
	charTokens := func(s string) int {
		n := len([]rune(s))
		if n == 0 {
			return 0
		}
		if float64(n) >= float64(maxEstimatedTokens)*1.6 {
			return maxEstimatedTokens
		}
		return int(math.Ceil(float64(n) / 1.6))
	}
	p := charTokens(prompt)
	c := charTokens(completion)
	total := p + c
	if total > maxEstimatedTokens {
		p = p * maxEstimatedTokens / total
		c = maxEstimatedTokens - p
		total = maxEstimatedTokens
	}
	if total == 0 {
		p = 1
		total = 1
	}
	if ratio > 0 && !math.IsNaN(ratio) {
		ratioTotal := maxEstimatedTokens
		if ratio < 1 {
			ratioTotal = int(math.Round(ratio * float64(maxEstimatedTokens)))
			if ratioTotal < 1 {
				ratioTotal = 1
			}
		}
		if ratioTotal > total {
			p = ratioTotal * p / total
			c = ratioTotal - p
		}
	}
	return engineUsage{PromptTokens: p, CompletionTokens: c}
}
