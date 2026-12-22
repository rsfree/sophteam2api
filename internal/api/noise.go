package api

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

// MiniMax 模板噪声与工具调用泄漏清洗。
//
// 背景：/code/v1 用只读 plan 模式 + `--tools ""` 运行引擎。MiniMax 模型
// （实测 MiniMax-M3.1-Flash / MiniMax-M4）在 plan 权限下偶尔仍会尝试调用
// Write 写 plan 文件、ExitPlanMode、Bash 等被禁用的工具，把 chat template
// 的原始特殊 token 和工具调用载荷直接吐进 assistant 正文：
//
//	]<]minimax[>[<tool_call>\n</mm:think>HTTPS 在 HTTP 基础上……
//	]<]minimax[>[<invoke name="functions.Bash">\n{"command":"pwd …"}</invoke>
//	我会先……写入计划文件。to=functions.Write code:\n{"path":"…","content":"# 计划…"}
//
// 处理口径：
//   - 只删除模板标记（ns token、XML 标签、畸形残片），保留标记之间的正文；
//   - Write 类调用的 JSON（path/file_path/filePath + content）抽出 content 作为正文；
//   - Bash / Read / AskUserQuestion / ExitPlanMode 等工具载荷整段丢弃，不把
//     容器路径、命令或内部理由泄漏给客户端；
//   - 整段都是无法恢复的泄漏（清洗后为空或仍残留模板碎片）时返回 Unusable，
//     由调用方按上游异常（502 invalid_upstream_response）处理，而不是返回空正文。
//
// 为避免误伤正常文本，只有整段文本里出现过触发标记（ns token、mm:think 标签、
// 明确的工具调用语法）才进入清洗；正常讨论 `<tool_call>` 字样或 JSON 的文本原样返回。

const minimaxNSToken = "]<]minimax[>["

// Write 正文抽取的内部占位符（不会下发）。
const (
	minimaxPlaceholderPrefix = "\x00minimax-content-"
	minimaxPlaceholderSuffix = "\x00"
)

var (
	// minimaxTriggerRe 判断文本是否含 MiniMax 模板噪声/工具调用泄漏。
	minimaxTriggerRe = regexp.MustCompile(
		`\]<\]minimax\[>\[|</?mm:think>|<container\.exec>|<step>\s*<tool_name>|to=functions\.[A-Za-z0-9_.]+\s+code|` +
			`\{\s*"name"\s*:\s*"(?:Bash|Write|Edit|Read|exec_command|run_terminal_cmd|list_mcp_resources|AskUserQuestion|ExitPlanMode)"\s*,\s*"arguments"`)

	// minimaxNSRe 删除 ns token 以及紧跟其后的 ` name:ExitPlanMode` 式残片。
	minimaxNSRe = regexp.MustCompile(`\]<\]minimax\[>\[(?:\s+name:[A-Za-z_][A-Za-z0-9_]*)?`)

	// minimaxParamRe 匹配 <parameter name="X">…</parameter>：content 保留内文，其余丢弃。
	minimaxParamRe = regexp.MustCompile(`(?s)<parameter\s+name\s*=\s*"([^"]*)"\s*>(.*?)(?:</parameter>|$)`)

	// minimaxMetaElementRes 整段删除只承载内部元数据的 XML 元素（含内容）。
	minimaxMetaTags       = []string{"file_path", "filePath", "path", "tool_name", "description"}
	minimaxMetaElementRes = func() []*regexp.Regexp {
		out := make([]*regexp.Regexp, 0, len(minimaxMetaTags))
		for _, tag := range minimaxMetaTags {
			out = append(out, regexp.MustCompile(`(?s)<`+tag+`(?:\s+[^>]*)?>.*?</`+tag+`>`))
		}
		return out
	}()

	// minimaxTagRe 匹配 MiniMax 模板标签（含 invokePlanMode、invoke_xxx 等变体）。
	minimaxTagRe = regexp.MustCompile(
		`</?(?:mm:think|tool_call|tool_calls|invoke[A-Za-z0-9_-]*|parameter|content|file_path|filePath|path|plan|question|step|tool_name|parameters|description|input|cmd|container\.exec|class|assistant|RE|tool)(?:\s+[^<>\n]{0,160})?\s*/?>`)
	// minimaxClassTagRe 匹配 `< class="RunCode">` 这种带空格的畸形标签。
	minimaxClassTagRe = regexp.MustCompile(`<\s*class\s*=\s*"[^"\n]*"\s*>`)
	// minimaxOpenInvokeRe 匹配未闭合/畸形的 `<invoke name="…` 片段。
	minimaxOpenInvokeRe = regexp.MustCompile(`(?:<)?/?invoke\s+name="[^"<>\n]{0,120}"?>?`)
	// minimaxAttrTailRe 匹配标签被删后残留的 ` name":"AskUserQuestion">` 片段。
	minimaxAttrTailRe = regexp.MustCompile(`\s+name"?\s*:\s*"[^"\n]{0,80}"\s*>`)
	// minimaxToFuncRe 匹配 `to=functions.X code` / `<to=functions.X code` / `(to=functions.X code♀json` 片段。
	minimaxToFuncRe = regexp.MustCompile(`(?:\bTODO\s+)?(?:<[^\s<]{0,2})?\s*to=functions\.[A-Za-z0-9_.]+\s+code[^\s\n{]*`)
	// minimaxToolCallTailRe 匹配 `<tool_call>file_operations_0fdf40">` 这类畸形属性残片。
	minimaxToolCallTailRe = regexp.MustCompile(`<tool_call>\s*[A-Za-z_][A-Za-z0-9_.-]*"\s*>`)
	// minimaxCommentaryTailRe 匹配 to=functions.X code 后的 `(commentary …)` 注释残片。
	minimaxCommentaryTailRe = regexp.MustCompile(`\s*\(commentary[^)\n]{0,80}\)`)
	// minimaxCoTStartRe 匹配英文思维链泄漏的典型开头（仅在已命中噪声时判定不可用）。
	minimaxCoTStartRe = regexp.MustCompile(`^(?:The user|We need|I need to|No tools|KEEP_UNUSED|It says|Hmm\b|Wait\b|The model|The previous)`)
	// minimaxBareLineTagRe 匹配标记删除后位于行首的缺 '<' 标签残片（如 `plan>`、`question>`）。
	minimaxBareLineTagRe = regexp.MustCompile(`(?m)^[ \t]*(?:tool_call|invoke[A-Za-z0-9_-]*|parameter|content|file_path|filePath|path|plan|question|input|cmd|step|tool_name|parameters|description)[ \t]*>[ \t]*\n?`)

	// minimaxResidueRe 是清洗后仍不允许出现的模板碎片，用于判定「不可恢复泄漏」。
	minimaxResidueRe = regexp.MustCompile(
		`\]<\]minimax\[>\[|</?mm:think>|<(?:/|!)?(?:tool_call|invoke[A-Za-z0-9_-]*|parameter|content|file_path|input|cmd|container\.exec|step|tool_name|assistant)\b|` +
			`to=functions\.|functions\.[A-Za-z_]+\b|"arguments"\s*:|"questions"\s*:\s*\[|</tool|invoke\s+name=|<[^\s<]{0,3}to=functions|<\p{Han}`)
)

// noiseResult 是一次 MiniMax 噪声清洗的结果。
type noiseResult struct {
	Text  string
	Noisy bool // 命中噪声/泄漏并执行了清洗
	// Unusable 表示整段都是无法恢复的泄漏（Text 为空），调用方应报上游异常。
	Unusable bool
}

// stripMiniMaxNoise 只做清洗、不区分是否整段泄漏的便捷包装（测试使用）。
func stripMiniMaxNoise(s string) string { return sanitizeMiniMaxText(s).Text }

// sanitizeMiniMaxText 清洗 MiniMax 模板噪声与泄漏的工具调用。
func sanitizeMiniMaxText(raw string) noiseResult {
	if raw == "" || !minimaxTriggerRe.MatchString(raw) {
		return noiseResult{Text: raw}
	}
	s := minimaxNSRe.ReplaceAllString(raw, "")
	s = minimaxParamRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := minimaxParamRe.FindStringSubmatch(m)
		if len(sub) == 3 && strings.EqualFold(strings.TrimSpace(sub[1]), "content") {
			return sub[2]
		}
		return ""
	})
	for _, re := range minimaxMetaElementRes {
		s = re.ReplaceAllString(s, "")
	}
	for i := 0; i < 8; i++ {
		before := s
		s = minimaxToolCallTailRe.ReplaceAllString(s, "")
		s = minimaxTagRe.ReplaceAllString(s, "")
		s = minimaxClassTagRe.ReplaceAllString(s, "")
		s = minimaxOpenInvokeRe.ReplaceAllString(s, "")
		s = minimaxAttrTailRe.ReplaceAllString(s, "")
		s = minimaxToFuncRe.ReplaceAllString(s, "")
		s = minimaxCommentaryTailRe.ReplaceAllString(s, "")
		s = minimaxBareLineTagRe.ReplaceAllString(s, "")
		if s == before {
			break
		}
	}
	// 去掉正文末尾被截断的 ns_token 残片（实测出现过尾部的 `]<]`）。
	s = trimMiniMaxTailFragment(strings.TrimRight(s, " \t\r\n"))

	var contents []string
	s = scrubMiniMaxJSON(s, &contents)

	// 抽到了 Write 正文：保留首个占位符之前的干净前文 + 抽取出的正文；
	// 占位符之后的通常是模型残留的思维链/工具碎片，整段丢弃。
	if len(contents) > 0 {
		prefix := ""
		if idx := strings.Index(s, minimaxPlaceholderPrefix); idx > 0 {
			prefix = s[:idx]
			if minimaxResidueRe.MatchString(prefix) || minimaxCoTStartRe.MatchString(strings.TrimSpace(prefix)) {
				prefix = ""
			}
		}
		out := joinMiniMaxText(prefix, contents)
		if out == "" || onlySymbols(out) {
			return noiseResult{Text: "", Noisy: true, Unusable: true}
		}
		return noiseResult{Text: out, Noisy: true}
	}

	s = strings.TrimSpace(cleanMiniMaxRunes(s))
	if minimaxResidueRe.MatchString(s) || onlySymbols(s) || minimaxCoTStartRe.MatchString(s) {
		return noiseResult{Text: "", Noisy: true, Unusable: true}
	}
	if s == "" {
		return noiseResult{Text: "", Noisy: true, Unusable: true}
	}
	return noiseResult{Text: s, Noisy: true}
}

// cleanMiniMaxRunes 去掉不可打印/私有区字符（实测泄漏里夹杂 \U0005ffff 之类垃圾），保留换行与制表符。
func cleanMiniMaxRunes(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' || r == '\r' {
			return r
		}
		if r < 0x20 || !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, s)
}

// trimMiniMaxTailFragment 去掉末尾被截断的 ns_token 残片（`]<]` 等）。
func trimMiniMaxTailFragment(s string) string {
	for k := len(minimaxNSToken) - 1; k >= 2; k-- {
		if strings.HasSuffix(s, minimaxNSToken[:k]) {
			return s[:len(s)-k]
		}
	}
	return s
}

// onlySymbols 判断文本是否只有空白与符号（没有字母/数字/汉字）。
func onlySymbols(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			return false
		}
	}
	return true
}

func joinMiniMaxText(prefix string, contents []string) string {
	var parts []string
	if prefix = strings.TrimSpace(cleanMiniMaxRunes(prefix)); prefix != "" {
		parts = append(parts, prefix)
	}
	for _, c := range contents {
		if c = strings.TrimSpace(c); c != "" {
			parts = append(parts, c)
		}
	}
	return strings.Join(parts, "\n\n")
}

// scrubMiniMaxJSON 扫描清洗后的 JSON 对象：
//   - Write 类调用（带 path/file_path/filePath + content，或 name 为 Write + arguments.content）
//     抽取 content 作为占位符，后续回填为正文；
//   - Bash / Read / RunCode / AskUserQuestion / ExitPlanMode 等工具载荷整段删除；
//   - 其余 JSON 原样保留。
func scrubMiniMaxJSON(s string, contents *[]string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		if s[i] != '{' {
			b.WriteByte(s[i])
			i++
			continue
		}
		end, ok := matchJSONObject(s, i)
		if !ok {
			b.WriteByte(s[i])
			i++
			continue
		}
		raw := s[i:end]
		var m map[string]any
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			b.WriteString(raw)
			i = end
			continue
		}
		switch classifyMiniMaxJSON(m) {
		case jsonActionExtract:
			content, _ := m["content"].(string)
			if args, ok := m["arguments"].(map[string]any); ok {
				content, _ = args["content"].(string)
			}
			idx := len(*contents)
			*contents = append(*contents, content)
			b.WriteString(fmt.Sprintf("%s%d%s", minimaxPlaceholderPrefix, idx, minimaxPlaceholderSuffix))
		case jsonActionDrop:
			// 丢弃整个工具载荷
		default:
			b.WriteString(raw)
		}
		i = end
	}
	return b.String()
}

type miniMaxJSONAction int

const (
	jsonActionKeep miniMaxJSONAction = iota
	jsonActionDrop
	jsonActionExtract
)

func hasAnyKey(m map[string]any, keys ...string) bool {
	for _, k := range keys {
		if _, ok := m[k]; ok {
			return true
		}
	}
	return false
}

func hasPathKey(m map[string]any) bool {
	return hasAnyKey(m, "path", "file_path", "filePath", "filepath")
}

func classifyMiniMaxJSON(m map[string]any) miniMaxJSONAction {
	if len(m) == 0 {
		return jsonActionDrop
	}
	if name, _ := m["name"].(string); name != "" {
		if args, ok := m["arguments"].(map[string]any); ok {
			if _, ok := args["content"].(string); ok && (strings.HasSuffix(strings.ToLower(name), "write") || hasPathKey(args)) {
				return jsonActionExtract
			}
			return jsonActionDrop
		}
		if hasAnyKey(m, "command", "cmd", "questions", "reason", "code") {
			return jsonActionDrop
		}
	}
	if content, ok := m["content"].(string); ok && content != "" && hasPathKey(m) {
		return jsonActionExtract
	}
	if hasAnyKey(m, "command", "cmd", "questions", "reason", "code", "workdir", "timeout_ms", "yield_time_ms", "max_output_tokens", "old_string", "new_string", "constants") {
		return jsonActionDrop
	}
	if hasAnyKey(m, "file_path", "filePath", "path") {
		// 只有路径、没有 content 的调用（Read / list 等）不对外泄漏。
		return jsonActionDrop
	}
	return jsonActionKeep
}

// matchJSONObject 从 s[start]（必须是 '{'）开始找配对的 '}'，正确处理字符串与转义。
func matchJSONObject(s string, start int) (int, bool) {
	depth := 0
	inString, escaped := false, false
	for i := start; i < len(s); i++ {
		c := s[i]
		if inString {
			if escaped {
				escaped = false
				continue
			}
			switch c {
			case '\\':
				escaped = true
			case '"':
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i + 1, true
			}
		}
	}
	return 0, false
}
