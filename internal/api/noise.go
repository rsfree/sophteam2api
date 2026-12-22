package api

import (
	"regexp"
	"strings"
)

// MiniMax 特殊 token 噪声清洗。
//
// 背景：/code/v1 用固定只读权限模式（plan）+ --tools "" 运行引擎。MiniMax 模型
// （实测 MiniMax-M3.1-Flash）在 plan 模式下偶尔仍尝试调用 Write 写 plan 文件、
// ExitPlanMode 等工具，把 chat template 的原始特殊 token 直接吐进 assistant 正文：
//
//	]<]minimax[>[<tool_call>\n</mm:think>HTTPS 在 HTTP 基础上……
//
// 其中 `]<]minimax[>[` 是 MiniMax 的命名空间 token（ns_token），`<tool_call>`、
// `</invoke>`、`<content>`、`<file_path>` 等是 XML 工具调用标签，`<mm:think>` /
// `</mm:think>` 是 thinking 标签。这些是模型侧泄漏，网关在 /code/v1 输出前剥离
// 标记、保留标记之间的正文（有时答案就写在泄漏的 <content> 参数里）。
//
// 为避免误伤正常文本，只有整段文本里出现过触发标记（ns_token 或 mm:think 标签）
// 才做清洗；正常讨论 `<tool_call>` 字样（例如代码示例）的文本原样返回。
const minimaxNSToken = "]<]minimax[>["

var (
	// minimaxTriggerRe 是进入清洗模式的信号：ns_token 或 MiniMax thinking 标签。
	minimaxTriggerRe = regexp.MustCompile(`\]<\]minimax\[>\[|</?mm:think>`)

	// minimaxStripRe 是触发后要删除的标记：ns_token、MiniMax XML 标签（可带属性）、
	// 以及缺失 '<' 的 invoke 残片（实测出现过 `invoke name="write">`、`/invoke name="Write">`）。
	minimaxStripRe = regexp.MustCompile(`\]<\]minimax\[>\[|</?(?:mm:think|tool_call|invoke|parameter|content|file_path|plan|question)(?:\s[^<>\n]{0,120})?>|/?invoke\s+name="[^"\n]{0,60}">`)

	// minimaxBareTagRe 是紧跟噪声标记后的缺 '<' 标签残片（实测 `plan>`、`question>`）。
	minimaxBareTagRe = regexp.MustCompile(`^(?:tool_call|invoke|parameter|content|file_path|plan|question|mm:think)>`)

	// minimaxNameColonRe 是紧跟 ns_token 后的 ` name:ExitPlanMode` 式残片。
	minimaxNameColonRe = regexp.MustCompile(`^\s+[A-Za-z_][A-Za-z0-9_]*:[A-Za-z_][A-Za-z0-9_]*`)
)

// stripMiniMaxNoise 清除 MiniMax 模型泄漏到正文里的 chat template 特殊标记。
// 不含触发标记的文本原样返回。
func stripMiniMaxNoise(s string) string {
	if s == "" || !minimaxTriggerRe.MatchString(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	i := 0
	for i < len(s) {
		loc := minimaxStripRe.FindStringIndex(s[i:])
		if loc == nil {
			b.WriteString(s[i:])
			break
		}
		start, end := i+loc[0], i+loc[1]
		b.WriteString(s[i:start])
		i = skipMiniMaxTagTail(s, end, s[start:end] == minimaxNSToken)
	}
	return trimMiniMaxTailFragment(b.String())
}

// skipMiniMaxTagTail 从标记结束处继续吞掉紧随其后的噪声片段：换行、另一个标记、
// 缺 '<' 的标签残片，以及 ns_token 后的 ` name:…` 残片。遇到正文立即停止。
func skipMiniMaxTagTail(s string, i int, afterNS bool) int {
	for i < len(s) {
		if strings.HasPrefix(s[i:], "\r\n") {
			i += 2
			afterNS = false
			continue
		}
		if s[i] == '\n' {
			i++
			afterNS = false
			continue
		}
		if loc := minimaxStripRe.FindStringIndex(s[i:]); loc != nil && loc[0] == 0 {
			afterNS = s[i:i+loc[1]] == minimaxNSToken
			i += loc[1]
			continue
		}
		if m := minimaxBareTagRe.FindString(s[i:]); m != "" {
			i += len(m)
			afterNS = false
			continue
		}
		if afterNS {
			if m := minimaxNameColonRe.FindString(s[i:]); m != "" {
				i += len(m)
				afterNS = false
				continue
			}
		}
		break
	}
	return i
}

// trimMiniMaxTailFragment 去掉正文末尾被截断的 ns_token 残片（实测出现过尾部的
// `]<]`，是模型在 ns_token 中途停下的泄漏）。
func trimMiniMaxTailFragment(s string) string {
	for k := len(minimaxNSToken) - 1; k >= 2; k-- {
		if strings.HasSuffix(s, minimaxNSToken[:k]) {
			return s[:len(s)-k]
		}
	}
	return s
}
