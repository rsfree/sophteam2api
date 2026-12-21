package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rsfree/sophteam2api/internal/code"
)

func TestFlattenMessagesFoldsToolResults(t *testing.T) {
	msgs := []chatMessage{
		{Role: "system", Content: json.RawMessage(`"你是助手"`)},
		{Role: "user", Content: json.RawMessage(`"北京天气"`)},
		{Role: "assistant", Content: json.RawMessage(`[{"type":"text","text":"我查一下"}]`)},
		{Role: "tool", Content: json.RawMessage(`"晴 25C"`)},
	}
	out, err := flattenMessages(msgs)
	if err != nil {
		t.Fatalf("flatten: %v", err)
	}
	for _, want := range []string{"系统指令：你是助手", "用户：北京天气", "助手：我查一下", "（工具返回：晴 25C）"} {
		if !strings.Contains(out, want) {
			t.Fatalf("缺少 %q，实际：%s", want, out)
		}
	}
	if strings.Contains(out, "tool_calls") {
		t.Fatal("不得伪造 tool_calls")
	}
}

func TestFlattenMessagesRejectsUnknownRole(t *testing.T) {
	if _, err := flattenMessages([]chatMessage{{Role: "wizard", Content: json.RawMessage(`"x"`)}}); err == nil {
		t.Fatal("未知角色应报错")
	}
}

func TestParseEngineEvent(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string // 逗号分隔的 Kind 序列
		text string // 首个 text 事件的内容
	}{
		{"assistant 文本", `{"type":"assistant","message":{"content":[{"type":"thinking","thinking":"x"},{"type":"text","text":"答案"}]}}`, "thinking,text", "答案"},
		{"只有思考", `{"type":"assistant","message":{"content":[{"type":"thinking","thinking":"x"}]}}`, "thinking", ""},
		{"成功终态", `{"type":"result","subtype":"success","is_error":false}`, "result", ""},
		{"拒答 406", `{"type":"result","is_error":true,"error_code":406}`, "refused", ""},
		{"其他错误", `{"type":"result","is_error":true,"error_code":500}`, "error", ""},
		{"非 JSON", `oops`, "", ""},
	}
	for _, c := range cases {
		evs := parseEngine([]byte(c.in))
		kinds := make([]string, 0, len(evs))
		var firstText string
		for _, ev := range evs {
			kinds = append(kinds, ev.Kind)
			if firstText == "" && ev.Kind == "text" {
				firstText = ev.Text
			}
		}
		if got := strings.Join(kinds, ","); got != c.want {
			t.Errorf("%s: Kind 序列 %q，期望 %q", c.name, got, c.want)
		}
		if firstText != c.text {
			t.Errorf("%s: 文本 %q，期望 %q", c.name, firstText, c.text)
		}
	}
}

// 同一条 assistant 消息里的铺垫文本与 tool_use 都是事实。
// 早期单事件实现只要存在 tool_use 就会丢弃同条消息的 text，这里钉住该回归。
func TestParseEngineKeepsTextBeforeToolUse(t *testing.T) {
	line := []byte(`{"type":"assistant","message":{"content":[{"type":"text","text":"我先看下文件"},{"type":"tool_use","id":"call-1","name":"Read","input":{"path":"a.go"}}]}}`)
	evs := parseEngine(line)
	if len(evs) != 2 {
		t.Fatalf("事件数 = %d，期望 2：%+v", len(evs), evs)
	}
	if evs[0].Kind != "text" || evs[0].Text != "我先看下文件" {
		t.Fatalf("首事件应为铺垫文本：%+v", evs[0])
	}
	if evs[1].Kind != "tool_use" || evs[1].ToolID != "call-1" || evs[1].Tool != "Read" {
		t.Fatalf("次事件应为工具调用：%+v", evs[1])
	}
	if evs[1].Args != `{"path":"a.go"}` {
		t.Fatalf("工具参数未透传：%q", evs[1].Args)
	}
}

// 并行工具调用：同一条消息内的每个 tool_use 都要下发，单事件实现只留最后一个。
func TestParseEngineKeepsAllToolUses(t *testing.T) {
	line := []byte(`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"call-1","name":"shell","input":{"cmd":"pwd"}},{"type":"tool_use","id":"call-2","name":"Read","input":{"path":"a.go"}}]}}`)
	evs := parseEngine(line)
	if len(evs) != 2 {
		t.Fatalf("事件数 = %d，期望 2：%+v", len(evs), evs)
	}
	if evs[0].ToolID != "call-1" || evs[1].ToolID != "call-2" {
		t.Fatalf("工具调用顺序或 id 出错：%+v", evs)
	}
}

// 同一条 user 消息可以携带多个工具结果，不能只取第一个。
func TestParseEngineKeepsAllToolResults(t *testing.T) {
	line := []byte(`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"call-1","content":"/tmp"},{"type":"tool_result","tool_use_id":"call-2","content":"package main","is_error":true}]}}`)
	evs := parseEngine(line)
	if len(evs) != 2 {
		t.Fatalf("事件数 = %d，期望 2：%+v", len(evs), evs)
	}
	if evs[0].ToolID != "call-1" || evs[1].ToolID != "call-2" {
		t.Fatalf("工具结果顺序或 id 出错：%+v", evs)
	}
	if !evs[1].IsError {
		t.Fatalf("is_error 未透传：%+v", evs[1])
	}
}

// 流式与非流式对同一工具结果必须裁到同一长度，不能因 stream 取值不同而不同。
func TestToolResultTruncationConsistent(t *testing.T) {
	long := strings.Repeat("字", toolResultMaxRunes+500)
	toolUse := []byte(`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"call-1","name":"shell","input":{}}]}}`)
	toolResultLine, err := json.Marshal(map[string]any{
		"type": "user",
		"message": map[string]any{"content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": "call-1", "content": long},
		}},
	})
	if err != nil {
		t.Fatalf("构造工具结果: %v", err)
	}
	terminal := []byte(`{"type":"result","is_error":false}`)

	// 非流式
	evCh := make(chan []byte, 3)
	errCh := make(chan error, 1)
	evCh <- toolUse
	evCh <- toolResultLine
	evCh <- terminal
	close(evCh)
	errCh <- nil
	close(errCh)
	out, err := collectCompletion(evCh, errCh)
	if err != nil {
		t.Fatalf("collect: %v", err)
	}
	if len(out.ToolResults) != 1 {
		t.Fatalf("工具结果数 = %d，期望 1：%+v", len(out.ToolResults), out.ToolResults)
	}
	nonStream := len([]rune(out.ToolResults[0].Content))

	// 流式
	evCh2 := make(chan []byte, 3)
	errCh2 := make(chan error, 1)
	evCh2 <- toolUse
	evCh2 <- toolResultLine
	evCh2 <- terminal
	close(evCh2)
	errCh2 <- nil
	close(errCh2)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	(&Server{}).chatStream(rec, req, "model", "model", outputLimits{}, evCh2, errCh2)

	stream := -1
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		payload, ok := strings.CutPrefix(line, "data: ")
		if !ok || !strings.Contains(payload, `"tool_result"`) {
			continue
		}
		var frame struct {
			Choices []struct {
				Delta struct {
					ToolResult *struct {
						Content string `json:"content"`
					} `json:"tool_result"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if json.Unmarshal([]byte(payload), &frame) != nil || len(frame.Choices) == 0 {
			continue
		}
		if tr := frame.Choices[0].Delta.ToolResult; tr != nil {
			stream = len([]rune(tr.Content))
		}
	}
	if stream < 0 {
		t.Fatalf("流式未下发 tool_result 帧：%s", rec.Body.String())
	}
	if stream != nonStream {
		t.Fatalf("流式截断 %d ≠ 非流式截断 %d", stream, nonStream)
	}
	if want := toolResultMaxRunes + 1; nonStream != want { // truncate 截断后追加一个省略号
		t.Fatalf("截断长度 = %d，期望 %d", nonStream, want)
	}
}

func TestPublicErrorEnvelopeHasFourKeys(t *testing.T) {
	rec := httptest.NewRecorder()
	writePublicError(rec, http.StatusBadRequest, "invalid_request_error", "invalid_request", msgInvalid)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 %d", rec.Code)
	}
	var body map[string]map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析: %v", err)
	}
	inner, ok := body["error"]
	if !ok {
		t.Fatal("缺少 error")
	}
	if len(inner) != 4 {
		t.Fatalf("error 必须是四键，实际 %d: %v", len(inner), inner)
	}
	for _, k := range []string{"message", "type", "param", "code"} {
		if _, ok := inner[k]; !ok {
			t.Fatalf("缺少 %s", k)
		}
	}
	if inner["param"] != nil {
		t.Fatal("param 必须为 null")
	}
	if strings.Contains(inner["message"].(string), "upstream") {
		t.Fatal("message 不得回显上游")
	}
}

func TestCollectCompletionRequiresTerminal(t *testing.T) {
	// 只有正文没有 result：必须报中断，不得伪造 stop。
	events := make(chan []byte, 2)
	errs := make(chan error, 1)
	events <- []byte(`{"type":"assistant","message":{"content":[{"type":"text","text":"半句"}]}}`)
	close(events)
	errs <- nil
	if _, err := collectCompletion(events, errs); err != errInterrupted {
		t.Fatalf("期望 errInterrupted，实际 %v", err)
	}
}

func TestCollectCompletionSuccess(t *testing.T) {
	events := make(chan []byte, 3)
	errs := make(chan error, 1)
	events <- []byte(`{"type":"assistant","message":{"content":[{"type":"text","text":"1+1="}]}}`)
	events <- []byte(`{"type":"assistant","message":{"content":[{"type":"text","text":"2"}]}}`)
	events <- []byte(`{"type":"result","is_error":false}`)
	close(events)
	errs <- nil
	out, err := collectCompletion(events, errs)
	if err != nil || out.Content != "1+1=2" {
		t.Fatalf("got (%q,%v)", out.Content, err)
	}
}

func TestCollectCompletionFoldsOrphanToolResults(t *testing.T) {
	events := make(chan []byte, 2)
	errs := make(chan error, 1)
	events <- []byte(`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"missing","content":"孤儿输出"}]}}`)
	events <- []byte(`{"type":"result","is_error":false}`)
	close(events)
	errs <- nil
	close(errs)

	out, err := collectCompletion(events, errs)
	if err != nil {
		t.Fatalf("collect: %v", err)
	}
	if out.Content != "（工具返回：孤儿输出）" {
		t.Fatalf("孤儿结果未折叠为正文：%q", out.Content)
	}
	if len(out.ToolResults) != 0 {
		t.Fatalf("孤儿结果不得作为扩展结果返回：%+v", out.ToolResults)
	}
}

func TestChatStreamFoldsOrphanToolResults(t *testing.T) {
	events := make(chan []byte, 2)
	errs := make(chan error, 1)
	events <- []byte(`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"missing","content":"孤儿输出"}]}}`)
	events <- []byte(`{"type":"result","is_error":false}`)
	close(events)
	errs <- nil
	close(errs)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	(&Server{}).chatStream(rec, req, "model", "model", outputLimits{}, events, errs)
	body := rec.Body.String()
	if !strings.Contains(body, `"content":"（工具返回：孤儿输出）"`) {
		t.Fatalf("SSE 正文未包含折叠结果：%s", body)
	}
	if strings.Contains(body, `"tool_result"`) {
		t.Fatalf("孤儿结果不得下发扩展帧：%s", body)
	}
}

func TestChatStreamDeduplicatesToolUse(t *testing.T) {
	events := make(chan []byte, 3)
	errs := make(chan error, 1)
	toolUse := []byte(`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"call-1","name":"shell","input":{"cmd":"pwd"}}]}}`)
	events <- toolUse
	events <- toolUse
	events <- []byte(`{"type":"result","is_error":false}`)
	close(events)
	errs <- nil
	close(errs)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	(&Server{}).chatStream(rec, req, "model", "model", outputLimits{}, events, errs)
	body := rec.Body.String()
	if got := strings.Count(body, `"tool_calls"`); got != 1 {
		t.Fatalf("tool_calls 帧数 = %d，期望 1：%s", got, body)
	}
	if got := strings.Count(body, `"id":"call-1"`); got != 1 {
		t.Fatalf("重复 tool_use 被下发，id 出现 %d 次：%s", got, body)
	}
}

func TestChatStreamErrorAndDoneAreSentAtMostOnce(t *testing.T) {
	events := make(chan []byte, 3)
	errs := make(chan error, 1)
	events <- []byte(`{"type":"result","is_error":false}`)
	events <- []byte(`{"type":"result","is_error":true,"error_code":500}`)
	events <- []byte(`{"type":"result","is_error":true,"error_code":500}`)
	close(events)
	errs <- errEngine
	close(errs)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	(&Server{}).chatStream(rec, req, "model", "model", outputLimits{}, events, errs)
	body := rec.Body.String()
	if got := strings.Count(body, `"message":"`+msgUpstream+`"`); got != 1 {
		t.Fatalf("error 帧数 = %d，期望 1：%s", got, body)
	}
	if got := strings.Count(body, "data: [DONE]"); got != 1 {
		t.Fatalf("[DONE] 帧数 = %d，期望 1：%s", got, body)
	}
}

// ── 入口模型重定向 ─────────────────────────

func testCatalog() []code.Model {
	return []code.Model{
		{Value: "auto", DisplayName: "Auto", PriceFactor: 0.3, IsDefault: true},
		{Value: "gmodel", DisplayName: "GLM-5.3", PriceFactor: 0.8},
		{Value: "qmodel_latest", DisplayName: "Qwen4-Max", PriceFactor: 0.4},
		{Value: "qfmodel", DisplayName: "Qwen3.8-Flash", PriceFactor: 0.04},
	}
}

func TestMatchModelRealName(t *testing.T) {
	cases := map[string]string{
		"GLM-5.3":   "gmodel",        // 真实名
		"glm-5.3":   "gmodel",        // 小写
		"Glm-5.3":   "gmodel",        // 混合大小写
		"GLM-5.3 ":  "gmodel",        // 带空格
		"Qwen4-Max": "qmodel_latest", // 真实名
		"qwen4-max": "qmodel_latest",
		"gmodel":    "gmodel", // 别名本身
		"GMODEL":    "gmodel", // 别名大写
		"Auto":      "auto",
		"auto":      "auto",
		"不存在的模型":    "不存在的模型", // 未知原样返回，不编造兜底
	}
	for in, want := range cases {
		if got := matchModel(testCatalog(), in); got != want {
			t.Errorf("matchModel(%q) = %q，期望 %q", in, got, want)
		}
	}
}

func TestMatchModelEmpty(t *testing.T) {
	if got := matchModel(testCatalog(), "  "); got != "  " {
		t.Fatalf("空模型名应原样返回，实际 %q", got)
	}
}

func TestDisplayOrValue(t *testing.T) {
	if got := displayOrValue(code.Model{Value: "gmodel", DisplayName: "GLM-5.3"}); got != "GLM-5.3" {
		t.Fatalf("有显示名时应用显示名，实际 %q", got)
	}
	if got := displayOrValue(code.Model{Value: "gmodel"}); got != "gmodel" {
		t.Fatalf("无显示名时应退回别名，实际 %q", got)
	}
}

// ── token 估算 ─────────────────────────────

func TestEstimateTokens(t *testing.T) {
	// ratio = 输入 token / 生效窗口：0.001114 × 1M → 1114 token（含固定系统开销）
	p, c, tt := estimateTokens(0.001114, "你好世界", 1_000_000)
	if p != 1114 {
		t.Fatalf("prompt = %d，期望 1114（ratio×生效窗口 1M）", p)
	}
	// 4 个 CJK 字符 → 2 token
	if c != 2 {
		t.Fatalf("completion = %d，期望 2（4 CJK / 2）", c)
	}
	if tt != p+c {
		t.Fatalf("total = %d，期望 %d", tt, p+c)
	}

	// ASCII 4 字符/token
	_, c2, _ := estimateTokens(0, "abcdefgh", 1_000_000)
	if c2 != 2 {
		t.Fatalf("ASCII completion = %d，期望 2", c2)
	}

	// 混合：4 CJK + 8 ASCII → 2 + 2 = 4
	_, c3, _ := estimateTokens(0, "你好世界abcdefgh", 1_000_000)
	if c3 != 4 {
		t.Fatalf("混合 completion = %d，期望 4", c3)
	}

	// 非空但极短时至少 1，避免显示 0
	_, c4, _ := estimateTokens(0, "a", 1_000_000)
	if c4 != 1 {
		t.Fatalf("极短 completion = %d，期望 1", c4)
	}

	// 空响应
	p5, c5, t5 := estimateTokens(0, "", 1_000_000)
	if p5 != 0 || c5 != 0 || t5 != 0 {
		t.Fatalf("空响应应全 0，实际 %d/%d/%d", p5, c5, t5)
	}

	// 窗口为 0（未知）时不估算 prompt，避免凭空放大/缩小
	p6, _, _ := estimateTokens(0.01, "", 0)
	if p6 != 0 {
		t.Fatalf("窗口为 0 时 prompt = %d，期望 0", p6)
	}
}

func TestUsageMapShape(t *testing.T) {
	m := usageMap(engineMeta{Ratio: 0.002}, "你好", 1_000_000)
	for _, k := range []string{"prompt_tokens", "completion_tokens", "total_tokens"} {
		if _, ok := m[k]; !ok {
			t.Fatalf("缺少字段 %s", k)
		}
	}
}

// 引擎上报真实 token 后 usage 优先用真值（不随窗口/字符估算变化）：
// prompt_tokens 已含缓存命中部分，缓存明细走 prompt_tokens_details.cached_tokens。
func TestUsageMapRealTokens(t *testing.T) {
	m := usageMap(engineMeta{InputTokens: 1285, OutputTokens: 175, CacheReadTokens: 384, Ratio: 0.001285}, "你好", 1_000_000)
	if m["prompt_tokens"] != 1285 || m["completion_tokens"] != 175 || m["total_tokens"] != 1460 {
		t.Fatalf("usage = %v", m)
	}
	det, ok := m["prompt_tokens_details"].(map[string]any)
	if !ok || det["cached_tokens"] != 384 {
		t.Fatalf("prompt_tokens_details = %v", m["prompt_tokens_details"])
	}
	// 无缓存命中时不带 details 键
	m2 := usageMap(engineMeta{InputTokens: 10, OutputTokens: 2}, "ok", 1_000_000)
	if _, ok := m2["prompt_tokens_details"]; ok {
		t.Fatalf("无缓存不应带 details: %v", m2)
	}
}

// 流式路径：result 带真实 token 时，末尾 usage chunk 用真值而不是估算，
// 并且 chatStream 把同一份元数据返回给调用方（记请求日志）。
func TestChatStreamUsesRealTokens(t *testing.T) {
	events := make(chan []byte, 3)
	errs := make(chan error, 1)
	events <- []byte(`{"type":"assistant","message":{"content":[{"type":"text","text":"1,2,3"}]}}`)
	events <- []byte(`{"type":"result","subtype":"success","is_error":false,"total_credits":0.02,"num_turns":1,"usage":{"input_tokens":1500,"output_tokens":900,"cache_read_input_tokens":384,"context_usage_ratio":0.0015},"modelUsage":{"mmodel":{"inputTokens":1500,"outputTokens":900,"cacheReadInputTokens":384}}}`)
	close(events)
	errs <- nil
	close(errs)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	meta := (&Server{}).chatStream(rec, req, "model", "model", outputLimits{}, events, errs)
	body := rec.Body.String()
	if !strings.Contains(body, `"prompt_tokens":1500`) || !strings.Contains(body, `"completion_tokens":900`) {
		t.Fatalf("流式 usage 未使用真实 token：%s", body)
	}
	if !strings.Contains(body, `"cached_tokens":384`) {
		t.Fatalf("流式 usage 缺少缓存明细：%s", body)
	}
	if strings.Contains(body, `"completion_tokens":1,`) {
		t.Fatalf("仍走了估算路径：%s", body)
	}
	if meta.InputTokens != 1500 || meta.OutputTokens != 900 || meta.CacheReadTokens != 384 || meta.Credits != 0.02 {
		t.Fatalf("chatStream 返回的元数据不完整: %+v", meta)
	}
}

// 流式被 max_tokens 截断：引擎真实 output_tokens 被夹到截断正文的估算值，
// 客户端看到的 usage 与收到的正文一致（credits 仍记全量，在请求日志里）。
func TestChatStreamClampsUsageWhenTruncated(t *testing.T) {
	events := make(chan []byte, 3)
	errs := make(chan error, 1)
	events <- []byte(`{"type":"assistant","message":{"content":[{"type":"text","text":"你好世界你好世界"}]}}`)
	events <- []byte(`{"type":"result","subtype":"success","is_error":false,"total_credits":0.5,"num_turns":1,"usage":{"input_tokens":1000,"output_tokens":900,"context_usage_ratio":0.001},"modelUsage":{"mmodel":{"inputTokens":1000,"outputTokens":900}}}`)
	close(events)
	errs <- nil
	close(errs)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	// 8 runes 截到 4 runes → 4 CJK / 2 = 2 token
	meta := (&Server{}).chatStream(rec, req, "model", "model", outputLimits{MaxRunes: 4}, events, errs)
	body := rec.Body.String()
	if !strings.Contains(body, `"finish_reason":"length"`) {
		t.Fatalf("应为 length 截断：%s", body)
	}
	if !strings.Contains(body, `"prompt_tokens":1000`) || !strings.Contains(body, `"completion_tokens":2`) || !strings.Contains(body, `"total_tokens":1002`) {
		t.Fatalf("截断后 usage 应夹到估算值：%s", body)
	}
	if meta.OutputTokens != 900 || meta.Credits != 0.5 {
		t.Fatalf("返回给请求日志的元数据应保留全量真值: %+v", meta)
	}
}

// 截断钳制只下调不上调：真实值不超过估算值时保持真实值。
func TestClampTruncatedUsage(t *testing.T) {
	u := map[string]any{"prompt_tokens": 100, "completion_tokens": 900, "total_tokens": 1000}
	clampTruncatedUsage(u, "你好世界") // 4 字 → 2 token
	if u["completion_tokens"] != 2 || u["total_tokens"] != 102 {
		t.Fatalf("clamp 后 = %v", u)
	}
	u2 := map[string]any{"prompt_tokens": 100, "completion_tokens": 1, "total_tokens": 101}
	clampTruncatedUsage(u2, "你好世界")
	if u2["completion_tokens"] != 1 {
		t.Fatalf("不应上调 completion_tokens: %v", u2)
	}
	// 估算路径同样适用：估算 ct=2，不变化
	u3 := usageMap(engineMeta{Ratio: 0.001}, "你好世界", 1_000_000)
	clampTruncatedUsage(u3, "你好世界")
	if u3["completion_tokens"] != 2 {
		t.Fatalf("估算 usage 不应被改: %v", u3)
	}
}

// 非流式 collectCompletion 同样带出真实 token（含缓存命中）。
func TestCollectCompletionRealTokens(t *testing.T) {
	events := make(chan []byte, 3)
	errs := make(chan error, 1)
	events <- []byte(`{"type":"assistant","message":{"content":[{"type":"text","text":"hi"}]}}`)
	events <- []byte(`{"type":"result","is_error":false,"total_credits":0.05,"num_turns":2,"usage":{"input_tokens":320,"output_tokens":40,"cache_read_input_tokens":100,"context_usage_ratio":0.00032}}`)
	close(events)
	errs <- nil
	close(errs)

	out, err := collectCompletion(events, errs)
	if err != nil {
		t.Fatalf("collect: %v", err)
	}
	e := out.Engine
	if e.InputTokens != 320 || e.OutputTokens != 40 || e.CacheReadTokens != 100 || e.NumTurns != 2 {
		t.Fatalf("engine meta = %+v", e)
	}
}

// usageWindow 是 context_usage_ratio 的分母，必须跟随 Runner 的 --context-window 配置：
// 全部拉满 1M 时除 efficient（只有 200K 档位）外都是 1M；关闭 flag 时回退模型默认窗口。
func TestUsageWindow(t *testing.T) {
	// 未装配 Runner：按生产默认（全部拉满 1M）
	s := &Server{}
	if got := s.usageWindow("gmodel"); got != 1_000_000 {
		t.Errorf("未装配 Runner gmodel = %v，期望 1_000_000", got)
	}
	if got := s.usageWindow("efficient"); got != 200_000 {
		t.Errorf("未装配 Runner efficient = %v，期望 200_000", got)
	}

	// Runner 配置 400K
	s2 := &Server{Code: code.New(code.Config{ContextWindow: 400_000})}
	if got := s2.usageWindow("gmodel"); got != 400_000 {
		t.Errorf("400K 配置 gmodel = %v，期望 400_000", got)
	}
	if got := s2.usageWindow("efficient"); got != 200_000 {
		t.Errorf("400K 配置 efficient = %v，期望 200_000（档位不匹配回退默认）", got)
	}

	// 关闭 flag（0）：回退各模型默认窗口 = maxInputTokens
	s3 := &Server{Code: code.New(code.Config{})}
	for alias, want := range map[string]float64{
		"gmodel": 180_000, "mmodel_latest": 180_000, "auto": 200_000,
		"efficient": 200_000, "dfmodel": 1_000_000, "qmodel_latest": 1_000_000,
	} {
		if got := s3.usageWindow(alias); got != want {
			t.Errorf("无 flag %s = %v，期望 %v", alias, got, want)
		}
	}

	// 关闭 flag 且模型未知：按默认 1M
	if got := s3.usageWindow("new-model"); got != 1_000_000 {
		t.Errorf("无 flag 未知模型 = %v，期望 1_000_000", got)
	}
}

// 同一 ratio 随生效窗口线性换算：窗口越大，估算出的 token 越多。
func TestEstimateTokensFollowsWindow(t *testing.T) {
	pa, _, _ := estimateTokens(0.01, "", 200_000)
	pb, _, _ := estimateTokens(0.01, "", 1_000_000)
	if pa != 2000 || pb != 10000 {
		t.Fatalf("200K=%d 1M=%d，期望 2000 / 10000", pa, pb)
	}
}

// ── 图片输入 ───────────────────────────────

func TestExtractImagesURLAndBase64(t *testing.T) {
	// 1x1 PNG 的 base64
	inline := "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="
	msgs := []chatMessage{
		{Role: "user", Content: json.RawMessage(`"历史消息"`)},
		{Role: "assistant", Content: json.RawMessage(`"好的"`)},
		{Role: "user", Content: json.RawMessage(`[
			{"type":"text","text":"这是什么"},
			{"type":"image_url","image_url":{"url":"https://example.com/a.png"}},
			{"type":"image_url","image_url":{"url":"` + inline + `"}}
		]`)},
	}
	got := extractImages(msgs)
	if len(got) != 2 {
		t.Fatalf("提取到 %d 张图，期望 2", len(got))
	}
	if got[0].Source.Type != "url" || got[0].Source.URL != "https://example.com/a.png" {
		t.Fatalf("URL 图异常: %+v", got[0])
	}
	if got[1].Source.Type != "base64" || got[1].Source.MediaType != "image/png" || got[1].Source.Data == "" {
		t.Fatalf("base64 图异常: %+v", got[1])
	}
}

// 私网 URL 必须被拒绝，否则服务会变成 SSRF 跳板。
func TestExtractImagesRejectsPrivateURL(t *testing.T) {
	bad := []string{
		"http://127.0.0.1/a.png",
		"http://localhost/a.png",
		"http://169.254.169.254/latest/meta-data/",
		"http://10.0.0.5/a.png",
		"http://192.168.1.1/a.png",
		"http://172.16.0.1/a.png",
		"http://[::1]/a.png",
		"http://metadata.internal/a.png",
	}
	for _, u := range bad {
		msgs := []chatMessage{{Role: "user", Content: json.RawMessage(`[
			{"type":"image_url","image_url":{"url":"` + u + `"}}]`)}}
		if got := extractImages(msgs); len(got) != 0 {
			t.Errorf("%s 应被拒绝，实际提取 %d 张", u, len(got))
		}
	}
	// 公网地址必须放行
	msgs := []chatMessage{{Role: "user", Content: json.RawMessage(`[
		{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}]`)}}
	if got := extractImages(msgs); len(got) != 1 {
		t.Fatal("公网 URL 应放行")
	}
}

// 非图片类型、纯文本消息不应产生图片块。
func TestExtractImagesIgnoresNonImage(t *testing.T) {
	msgs := []chatMessage{
		{Role: "user", Content: json.RawMessage(`"纯文本"`)},
	}
	if got := extractImages(msgs); got != nil {
		t.Fatalf("纯文本不应提取图片，实际 %+v", got)
	}
	msgs = []chatMessage{{Role: "user", Content: json.RawMessage(`[
		{"type":"text","text":"hi"},{"type":"input_audio","input_audio":{}}]`)}}
	if got := extractImages(msgs); got != nil {
		t.Fatalf("非 image_url 类型应忽略，实际 %+v", got)
	}
}

// 远程图片必须由服务端下载后内联：引擎不会自己拉 url 型图片。
func TestResolveImageURLsFetchesAndInlines(t *testing.T) {
	png := []byte("\x89PNG\r\n\x1a\n" + "fake-body")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/notimage" {
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<html>"))
			return
		}
		w.Header().Set("Content-Type", "image/png; charset=binary")
		_, _ = w.Write(png)
	}))
	defer srv.Close()

	in := []code.ImageBlock{
		{Type: "image", Source: code.ImageSource{Type: "url", URL: "http://images.example/a.png"}},
		{Type: "image", Source: code.ImageSource{Type: "url", URL: "http://images.example/notimage"}},
		{Type: "image", Source: code.ImageSource{Type: "base64", MediaType: "image/png", Data: "AAA"}},
	}
	out := resolveImagesWithClient(in, localImageClient(t, srv))
	if len(out) != 2 {
		t.Fatalf("结果 = %d，期望 2（非图片被丢弃，base64 保留）", len(out))
	}
	if out[0].Source.Type != "base64" || out[0].Source.MediaType != "image/png" || out[0].Source.Data == "" {
		t.Fatalf("URL 未转 base64: %+v", out[0])
	}
	if out[0].Source.MediaType != "image/png" {
		t.Fatalf("media_type 应去掉 charset 参数: %q", out[0].Source.MediaType)
	}
	if out[1].Source.Type != "base64" || out[1].Source.Data != "AAA" {
		t.Fatalf("原有 base64 块应原样保留: %+v", out[1])
	}
}

// 拉取失败不能拖垮整个请求。
func TestResolveImageURLsDropsFailures(t *testing.T) {
	in := []code.ImageBlock{
		{Type: "image", Source: code.ImageSource{Type: "url", URL: "http://127.0.0.1:1/nope.png"}},
	}
	if out := resolveImageURLs(in); len(out) != 0 {
		t.Fatalf("失败应丢弃，实际 %d 条", len(out))
	}
}

// 多图必须并行下载：串行会让 3 张 100ms 的图变成 300ms。
func TestResolveImageURLsParallel(t *testing.T) {
	png := []byte("\x89PNG\r\n\x1a\n" + "x")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(100 * time.Millisecond)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(png)
	}))
	defer srv.Close()

	in := []code.ImageBlock{
		{Type: "image", Source: code.ImageSource{Type: "url", URL: "http://images.example/1.png"}},
		{Type: "image", Source: code.ImageSource{Type: "url", URL: "http://images.example/2.png"}},
		{Type: "image", Source: code.ImageSource{Type: "url", URL: "http://images.example/3.png"}},
	}
	start := time.Now()
	out := resolveImagesWithClient(in, localImageClient(t, srv))
	el := time.Since(start)

	if len(out) != 3 {
		t.Fatalf("结果 = %d，期望 3", len(out))
	}
	// 串行至少 300ms；并行应在 200ms 内（留足 CI 抖动余量）
	if el > 250*time.Millisecond {
		t.Fatalf("耗时 %v，看起来没有并行（串行应 ≥300ms）", el)
	}
	// 顺序必须与请求一致
	for i := 1; i <= 3; i++ {
		if out[i-1].Source.Type != "base64" {
			t.Fatalf("第 %d 张未内联", i)
		}
	}
}

// ── 输出参数控制 ───────────────────────────

func TestParseOutputLimits(t *testing.T) {
	mt := 10
	mct := 20
	cases := []struct {
		name     string
		req      chatRequest
		wantRune int
		wantStop int
	}{
		{"无限制", chatRequest{}, 0, 0},
		{"max_tokens", chatRequest{MaxTokens: &mt}, 20, 0},
		{"max_completion_tokens", chatRequest{MaxCompletionTokens: &mct}, 40, 0},
		{"stop 单值", chatRequest{Stop: json.RawMessage(`"\n\n"`)}, 0, 1},
		{"stop 数组", chatRequest{Stop: json.RawMessage(`["a","b"]`)}, 0, 2},
		{"stop 空数组", chatRequest{Stop: json.RawMessage(`[]`)}, 0, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			l := parseOutputLimits(&c.req)
			if l.MaxRunes != c.wantRune {
				t.Errorf("MaxRunes = %d，期望 %d", l.MaxRunes, c.wantRune)
			}
			if len(l.Stops) != c.wantStop {
				t.Errorf("Stops = %v，期望 %d 个", l.Stops, c.wantStop)
			}
		})
	}
}

func TestOutputLimitsTruncate(t *testing.T) {
	// 长度截断
	l := outputLimits{MaxRunes: 5}
	got, cut := l.truncate("一二三四五六七八")
	if got != "一二三四五" || !cut {
		t.Fatalf("长度截断 = %q cut=%v", got, cut)
	}
	// 停止词截断
	l = outputLimits{Stops: []string{"。"}}
	got, cut = l.truncate("你好。世界")
	if got != "你好" || !cut {
		t.Fatalf("停止词截断 = %q cut=%v", got, cut)
	}
	// 未触发
	if got, cut := (outputLimits{MaxRunes: 100}).truncate("短"); got != "短" || cut {
		t.Fatalf("不应截断: %q %v", got, cut)
	}
	// 停止词优先于长度：先按 stop 切，再判长度
	l = outputLimits{MaxRunes: 2, Stops: []string{"。"}}
	got, cut = l.truncate("你好。世界")
	if got != "你好" || !cut {
		t.Fatalf("组合截断 = %q cut=%v", got, cut)
	}
}

func TestFinishReason(t *testing.T) {
	if finishReason(true) != "length" {
		t.Fatal("截断应返回 length")
	}
	if finishReason(false) != "stop" {
		t.Fatal("未截断应返回 stop")
	}
}

func TestHitStop(t *testing.T) {
	l := outputLimits{Stops: []string{"END"}}
	if !l.hitStop("abc END def") {
		t.Fatal("应命中停止词")
	}
	if l.hitStop("abc def") {
		t.Fatal("不应命中")
	}
}

// ── 思考强度 ───────────────────────────────

func TestParseThink(t *testing.T) {
	str := func(s string) *string { return &s }
	cases := []struct {
		name       string
		req        chatRequest
		wantMode   string
		wantBudget int
		wantEffort string
		wantErr    bool
	}{
		{"缺省 → 零值（不传任何 flag）", chatRequest{}, "", 0, "", false},
		{"effort=low", chatRequest{ReasoningEffort: str("low")}, "", 0, "low", false},
		{"effort 大写归一", chatRequest{ReasoningEffort: str("HIGH")}, "", 0, "high", false},
		{"effort=max（引擎原生）", chatRequest{ReasoningEffort: str("max")}, "", 0, "max", false},
		{"minimal 映射到 low", chatRequest{ReasoningEffort: str("minimal")}, "", 0, "low", false},
		{"effort 非法", chatRequest{ReasoningEffort: str("turbo")}, "", 0, "", true},
		{"effort 空串视为未传", chatRequest{ReasoningEffort: str("  ")}, "", 0, "", false},
		{"thinking 字符串 disabled", chatRequest{Thinking: json.RawMessage(`"disabled"`)}, "disabled", 0, "", false},
		{"thinking 字符串 adaptive", chatRequest{Thinking: json.RawMessage(`"adaptive"`)}, "adaptive", 0, "", false},
		{"thinking 非法字符串", chatRequest{Thinking: json.RawMessage(`"sometimes"`)}, "", 0, "", true},
		{"thinking 对象 + budget_tokens",
			chatRequest{Thinking: json.RawMessage(`{"type":"enabled","budget_tokens":2048}`)}, "enabled", 2048, "", false},
		{"thinking 对象 + budget 别名",
			chatRequest{Thinking: json.RawMessage(`{"type":"enabled","budget":1024}`)}, "enabled", 1024, "", false},
		{"budget 越界", chatRequest{Thinking: json.RawMessage(`{"type":"enabled","budget_tokens":999999}`)}, "", 0, "", true},
		{"budget 负数", chatRequest{Thinking: json.RawMessage(`{"type":"enabled","budget_tokens":-1}`)}, "", 0, "", true},
		{"disabled 压过 effort", chatRequest{
			ReasoningEffort: str("high"), Thinking: json.RawMessage(`"disabled"`)}, "disabled", 0, "", false},
		{"effort + enabled 共存（enabled 无 budget 降级 adaptive）", chatRequest{
			ReasoningEffort: str("high"), Thinking: json.RawMessage(`"enabled"`)}, "adaptive", 0, "high", false},
		{"thinking 字符串 enabled 降级 adaptive",
			chatRequest{Thinking: json.RawMessage(`"enabled"`)}, "adaptive", 0, "", false},
		{"thinking 对象 enabled 无 budget 降级 adaptive",
			chatRequest{Thinking: json.RawMessage(`{"type":"enabled"}`)}, "adaptive", 0, "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := parseThink(&c.req)
			if c.wantErr {
				if err == nil {
					t.Fatalf("期望报错，实际 %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("意外报错: %v", err)
			}
			if got.Mode != c.wantMode || got.Budget != c.wantBudget || got.Effort != c.wantEffort {
				t.Fatalf("= %+v，期望 mode=%q budget=%d effort=%q",
					got, c.wantMode, c.wantBudget, c.wantEffort)
			}
		})
	}
}
