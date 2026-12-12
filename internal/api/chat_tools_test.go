package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rsfree/sophteam2api/internal/code"
	"github.com/rsfree/sophteam2api/internal/mcp"
)

func TestParseToolsPassesSchemaThrough(t *testing.T) {
	raw := json.RawMessage(`[{"type":"function","function":{"name":"get_weather","description":"查天气","parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}}]`)
	tools, err := parseTools(raw)
	if err != nil {
		t.Fatalf("parseTools: %v", err)
	}
	if len(tools) != 1 || tools[0].Name != "get_weather" {
		t.Fatalf("解析结果异常: %+v", tools)
	}
	// JSON Schema 必须原样透传：改写会让客户端声明的参数与引擎看到的不一致。
	var schema map[string]any
	if err := json.Unmarshal(tools[0].InputSchema, &schema); err != nil {
		t.Fatalf("schema 不合法: %v", err)
	}
	if _, ok := schema["required"].([]any); !ok {
		t.Fatalf("required 丢失: %v", schema)
	}
}

func TestParseToolsRejectsUnsupported(t *testing.T) {
	cases := map[string]string{
		"非 function 类型": `[{"type":"web_search"}]`,
		"缺 name":        `[{"type":"function","function":{"parameters":{}}}]`,
		"不是数组":          `{"name":"x"}`,
	}
	for name, raw := range cases {
		if _, err := parseTools(json.RawMessage(raw)); err == nil {
			t.Fatalf("%s 应报错，不能静默忽略", name)
		}
	}
}

func TestToolCallIDNormalizesBothForms(t *testing.T) {
	cases := map[string]string{
		`1`:     "1",
		`"c1"`:  "c1",
		`"a-b"`: "a-b",
		`""`:    "",
	}
	for in, want := range cases {
		got := toolCallID(json.RawMessage(in))
		if got != want {
			t.Errorf("toolCallID(%s) = %q，期望 %q", in, got, want)
		}
	}
}

func TestLastToolMessagesTakesTrailingRun(t *testing.T) {
	msgs := []chatMessage{
		{Role: "user", Content: json.RawMessage(`"hi"`)},
		{Role: "assistant", Content: json.RawMessage(`"x"`)},
		{Role: "tool", ToolCallID: "c1", Content: json.RawMessage(`"晴"`)},
		{Role: "tool", ToolCallID: "c2", Content: json.RawMessage(`"25C"`)},
	}
	got := lastToolMessages(msgs)
	if len(got) != 2 || got[0].ToolCallID != "c1" || got[1].ToolCallID != "c2" {
		t.Fatalf("应取出末尾两个工具结果: %+v", got)
	}
}

func TestLastToolMessagesNoneWhenMiddle(t *testing.T) {
	msgs := []chatMessage{
		{Role: "tool", ToolCallID: "c1", Content: json.RawMessage(`"x"`)},
		{Role: "user", Content: json.RawMessage(`"继续"`)},
	}
	if got := lastToolMessages(msgs); len(got) != 0 {
		t.Fatalf("末尾不是工具结果时不应进入回填路径: %+v", got)
	}
}

func newDriveSession() (*code.Session, chan []byte, chan mcp.Call, chan error) {
	events := make(chan []byte, 8)
	calls := make(chan mcp.Call, 4)
	errs := make(chan error, 1)
	return &code.Session{Events: events, Calls: calls, Errs: errs}, events, calls, errs
}

func TestDriveTurnCollectsTextUntilResult(t *testing.T) {
	sess, events, _, _ := newDriveSession()
	events <- []byte(`{"type":"assistant","message":{"content":[{"type":"text","text":"1+1="}]}}`)
	events <- []byte(`{"type":"assistant","message":{"content":[{"type":"text","text":"2"}]}}`)
	events <- []byte(`{"type":"result","is_error":false}`)

	var streamed []string
	out := driveTurn(context.Background(), sess, func(s string) { streamed = append(streamed, s) })
	if out.Err != nil {
		t.Fatalf("driveTurn: %v", out.Err)
	}
	if out.Text != "1+1=2" {
		t.Fatalf("正文 = %q", out.Text)
	}
	if len(out.Calls) != 0 {
		t.Fatalf("不应有工具调用: %+v", out.Calls)
	}
	// 回调必须逐段触发，流式才能边生成边发。
	if len(streamed) != 2 || streamed[0] != "1+1=" || streamed[1] != "2" {
		t.Fatalf("流式片段异常: %v", streamed)
	}
}

func TestDriveTurnSuspendsOnToolCall(t *testing.T) {
	sess, events, calls, _ := newDriveSession()
	events <- []byte(`{"type":"assistant","message":{"content":[{"type":"text","text":"我查一下"}]}}`)
	calls <- mcp.Call{ID: json.RawMessage(`"c1"`), Name: "get_weather", Arguments: json.RawMessage(`{"city":"北京"}`)}

	start := time.Now()
	out := driveTurn(context.Background(), sess, nil)
	if out.Err != nil {
		t.Fatalf("driveTurn: %v", out.Err)
	}
	if len(out.Calls) != 1 || out.Calls[0].Name != "get_weather" {
		t.Fatalf("应挂起工具调用: %+v", out.Calls)
	}
	if out.Text != "我查一下" {
		t.Fatalf("挂起前的正文应保留: %q", out.Text)
	}
	// 必须走静默窗口再返回，确保并行调用收齐。
	if elapsed := time.Since(start); elapsed < toolCollectWindow {
		t.Fatalf("过早返回（%v），并行调用会漏", elapsed)
	}
}

func TestDriveTurnCollectsParallelCalls(t *testing.T) {
	sess, _, calls, _ := newDriveSession()
	calls <- mcp.Call{ID: json.RawMessage(`1`), Name: "a"}
	calls <- mcp.Call{ID: json.RawMessage(`2`), Name: "b"}

	out := driveTurn(context.Background(), sess, nil)
	if len(out.Calls) != 2 {
		t.Fatalf("并行调用应全部收集，实际 %d", len(out.Calls))
	}
}

func TestDriveTurnRefusedIsNotAnError(t *testing.T) {
	sess, events, _, _ := newDriveSession()
	events <- []byte(`{"type":"result","is_error":true,"error_code":406}`)

	out := driveTurn(context.Background(), sess, nil)
	if !out.Refused {
		t.Fatalf("406 应标记为拒答: %+v", out)
	}
	if out.Err != nil {
		t.Fatal("拒答不是传输错误，不应回 5xx")
	}
}

func TestDriveTurnClosedEventsWithoutTerminal(t *testing.T) {
	sess, events, _, errs := newDriveSession()
	events <- []byte(`{"type":"assistant","message":{"content":[{"type":"text","text":"半句"}]}}`)
	close(events)
	errs <- nil

	out := driveTurn(context.Background(), sess, nil)
	if out.Err == nil {
		t.Fatal("缺终态必须报错，不得伪造 stop")
	}
}

// ── 输出帧契约 ────────────────────────────

// 流式工具调用必须按 role → content → tool_calls → finish=tool_calls → [DONE] 输出，
// 且每帧是合法 JSON：客户端按帧解析，顺序错会拼不出调用。
func TestWriteToolTurnCallsStreamFrameOrder(t *testing.T) {
	calls := []toolCall{
		{ID: "1", Type: "function"},
		{ID: "2", Type: "function"},
	}
	calls[0].Function.Name = "read"
	calls[0].Function.Arguments = `{"path":"a"}`
	calls[1].Function.Name = "run"
	calls[1].Function.Arguments = `{"cmd":"ls"}`

	rec := httptest.NewRecorder()
	(&Server{}).writeToolTurnCalls(rec, true, "auto", "我先看下", calls, engineMeta{})

	var kinds []string
	var toolFrames []map[string]any
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		payload, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		if payload == "[DONE]" {
			kinds = append(kinds, "done")
			continue
		}
		var frame map[string]any
		if err := json.Unmarshal([]byte(payload), &frame); err != nil {
			t.Fatalf("SSE 帧不是合法 JSON: %v / %s", err, payload)
		}
		// usage 帧按 OpenAI 约定带空的 choices 数组，这里要跳过，
		// 否则下面的 [0] 会越界。
		choices, _ := frame["choices"].([]any)
		if len(choices) == 0 {
			if _, ok := frame["usage"]; ok {
				kinds = append(kinds, "usage")
			}
			continue
		}
		delta := choices[0].(map[string]any)["delta"].(map[string]any)
		switch {
		case delta["role"] != nil:
			kinds = append(kinds, "role")
		case delta["content"] != nil:
			kinds = append(kinds, "content")
		case delta["tool_calls"] != nil:
			kinds = append(kinds, "tool_calls")
			toolFrames = append(toolFrames, delta)
		}
		finish := frame["choices"].([]any)[0].(map[string]any)["finish_reason"]
		if finish == "tool_calls" {
			kinds = append(kinds, "finish")
		}
	}
	// 末帧前有一个标准 usage chunk（choices 为空数组）
	want := []string{"role", "content", "tool_calls", "tool_calls", "usage", "finish", "done"}
	if strings.Join(kinds, ",") != strings.Join(want, ",") {
		t.Fatalf("帧序 = %v，期望 %v", kinds, want)
	}
	// index 必须自增且唯一：客户端靠它把参数片段归位。
	for i, f := range toolFrames {
		tc := f["tool_calls"].([]any)[0].(map[string]any)
		if int(tc["index"].(float64)) != i {
			t.Fatalf("第 %d 帧 index = %v", i, tc["index"])
		}
		if tc["function"].(map[string]any)["arguments"] == nil {
			t.Fatal("arguments 必须是完整字符串，不能省略")
		}
	}
}

func TestWriteToolTurnCallsNonStreamShape(t *testing.T) {
	var c toolCall
	c.ID = "1"
	c.Type = "function"
	c.Function.Name = "echo"
	c.Function.Arguments = `{"text":"hi"}`

	rec := httptest.NewRecorder()
	(&Server{}).writeToolTurnCalls(rec, false, "auto", "", []toolCall{c}, engineMeta{})

	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析: %v", err)
	}
	choice := body["choices"].([]any)[0].(map[string]any)
	if choice["finish_reason"] != "tool_calls" {
		t.Fatalf("finish_reason = %v", choice["finish_reason"])
	}
	msg := choice["message"].(map[string]any)
	if msg["role"] != "assistant" {
		t.Fatalf("role = %v", msg["role"])
	}
	if _, ok := msg["content"].(string); !ok {
		t.Fatal("content 必须是字符串（空串而非 null）")
	}
	tcs := msg["tool_calls"].([]any)
	if len(tcs) != 1 {
		t.Fatalf("tool_calls 数 = %d", len(tcs))
	}
	fn := tcs[0].(map[string]any)["function"].(map[string]any)
	if fn["name"] != "echo" || fn["arguments"] != `{"text":"hi"}` {
		t.Fatalf("function 字段异常: %v", fn)
	}
}

// ── 请求侧边界 ────────────────────────────

func TestToolChoiceNoneDisablesTools(t *testing.T) {
	if !toolChoiceNone(json.RawMessage(`"none"`)) {
		t.Fatal("tool_choice=none 必须被识别")
	}
	if toolChoiceNone(json.RawMessage(`"auto"`)) {
		t.Fatal("auto 不能误判成 none")
	}
	if toolChoiceNone(json.RawMessage(`{"type":"function","function":{"name":"x"}}`)) {
		t.Fatal("对象形态不是 none")
	}
}

func TestParseToolsFromFunctionsField(t *testing.T) {
	// 旧版 functions 字段与 tools 同构，应能直接走同一条路。
	legacy := json.RawMessage(`[{"name":"echo","description":"回显","parameters":{"type":"object","properties":{}}}]`)
	tools, err := parseTools(firstNonEmptyRaw(nil, legacy))
	if err != nil {
		t.Fatalf("functions 兼容失败: %v", err)
	}
	if len(tools) != 1 || tools[0].Name != "echo" {
		t.Fatalf("解析异常: %+v", tools)
	}
}

func TestFirstNonEmptyRawPrefersTools(t *testing.T) {
	got := firstNonEmptyRaw(json.RawMessage(`[{"a":1}]`), json.RawMessage(`[{"b":2}]`))
	if string(got) != `[{"a":1}]` {
		t.Fatalf("应优先 tools，实际 %s", got)
	}
	if got := firstNonEmptyRaw(nil, nil); got != nil {
		t.Fatalf("都为 nil 时应返回 nil，实际 %s", got)
	}
}

func TestDriveTurnCtxCancel(t *testing.T) {
	sess, _, _, _ := newDriveSession()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	out := driveTurn(ctx, sess, nil)
	if out.Err == nil {
		t.Fatal("取消必须返回错误，不能当成成功")
	}
}

// ── 脏历史自愈（适配契约） ─────────────────

// 孤儿结果：找不到挂起会话的工具结果必须折叠成文本，不能 404。
func TestFoldOrphanToolResultsFoldsUnknown(t *testing.T) {
	msgs := []chatMessage{
		{Role: "user", Content: json.RawMessage(`"继续"`)},
		{Role: "tool", ToolCallID: "gone", Content: json.RawMessage(`"结果A"`)},
	}
	out, folded := foldOrphanToolResults(msgs)
	if folded != 1 {
		t.Fatalf("折叠数 = %d，期望 1", folded)
	}
	if out[1].Role != "user" {
		t.Fatalf("孤儿结果应变成 user 文本，实际 role=%s", out[1].Role)
	}
	if !strings.Contains(string(out[1].Content), "（工具返回：结果A）") {
		t.Fatalf("折叠内容异常: %s", out[1].Content)
	}
}

// 命中挂起会话的结果必须原样保留，否则回填轮拿不到 tool_call_id。
func TestFoldOrphanToolResultsKeepsLive(t *testing.T) {
	toolsPool.mu.Lock()
	toolsPool.byID["live"] = &toolSession{}
	toolsPool.mu.Unlock()
	t.Cleanup(func() {
		toolsPool.mu.Lock()
		delete(toolsPool.byID, "live")
		toolsPool.mu.Unlock()
	})

	msgs := []chatMessage{{Role: "tool", ToolCallID: "live", Content: json.RawMessage(`"x"`)}}
	out, folded := foldOrphanToolResults(msgs)
	if folded != 0 || out[0].Role != "tool" {
		t.Fatalf("有效回填被误折叠: folded=%d role=%s", folded, out[0].Role)
	}
}

// 同一 id 重复声明：只有第一次能命中会话，其余按孤儿折叠。
func TestFoldOrphanToolResultsDedupesSameID(t *testing.T) {
	toolsPool.mu.Lock()
	toolsPool.byID["dup"] = &toolSession{}
	toolsPool.mu.Unlock()
	t.Cleanup(func() {
		toolsPool.mu.Lock()
		delete(toolsPool.byID, "dup")
		toolsPool.mu.Unlock()
	})

	msgs := []chatMessage{
		{Role: "tool", ToolCallID: "dup", Content: json.RawMessage(`"first"`)},
		{Role: "tool", ToolCallID: "dup", Content: json.RawMessage(`"second"`)},
	}
	out, folded := foldOrphanToolResults(msgs)
	if folded != 1 {
		t.Fatalf("应只折叠第二个，实际 %d", folded)
	}
	if out[0].Role != "tool" || out[1].Role != "user" {
		t.Fatalf("去重后角色异常: %s / %s", out[0].Role, out[1].Role)
	}
}

// 未闭环调用：有 tool_calls 但没有结果，必须写进投影文本留痕。
func TestFlattenMessagesRecordsUnclosedToolCalls(t *testing.T) {
	var tc toolCall
	tc.ID = "1"
	tc.Type = "function"
	tc.Function.Name = "read"
	tc.Function.Arguments = `{"path":"a"}`

	msgs := []chatMessage{
		{Role: "user", Content: json.RawMessage(`"看一下"`)},
		{Role: "assistant", Content: json.RawMessage(`""`), ToolCalls: []toolCall{tc}},
	}
	out, err := flattenMessages(msgs)
	if err != nil {
		t.Fatalf("flatten: %v", err)
	}
	if !strings.Contains(out, "曾调用") || !strings.Contains(out, "read") {
		t.Fatalf("未闭环调用被静默丢弃: %s", out)
	}
	if !strings.Contains(out, "结果未回传") {
		t.Fatalf("应标明结果缺失: %s", out)
	}
}

// 折叠必须先于 prompt 生成：顺序错了，孤儿结果进了折叠却没进引擎
// （实测表现为模型对折叠内容完全无知）。
func TestPrepareToolTurnFoldsBeforePrompt(t *testing.T) {
	req := &chatRequest{Messages: []chatMessage{
		{Role: "user", Content: json.RawMessage(`"还记得温度吗"`)},
		{Role: "tool", ToolCallID: "dead-id", Content: json.RawMessage(`"北京晴 25 度"`)},
	}}
	prompt, backfill, err := prepareToolTurn(req)
	if err != nil {
		t.Fatalf("prepareToolTurn: %v", err)
	}
	if len(backfill) != 0 {
		t.Fatalf("孤儿结果不应产生回填: %+v", backfill)
	}
	if !strings.Contains(prompt, "25 度") {
		t.Fatalf("折叠内容未进入 prompt: %q", prompt)
	}
	// 且入参被就地修正，后续路径判定看到的是修复后的历史
	if req.Messages[1].Role != "user" {
		t.Fatalf("req.Messages 未被修正: %s", req.Messages[1].Role)
	}
}

// 回填轮不需要 prompt，但必须返回 backfill。
func TestPrepareToolTurnReturnsBackfillWithoutPrompt(t *testing.T) {
	toolsPool.mu.Lock()
	toolsPool.byID["live"] = &toolSession{}
	toolsPool.mu.Unlock()
	t.Cleanup(func() {
		toolsPool.mu.Lock()
		delete(toolsPool.byID, "live")
		toolsPool.mu.Unlock()
	})

	req := &chatRequest{Messages: []chatMessage{
		{Role: "user", Content: json.RawMessage(`"hi"`)},
		{Role: "tool", ToolCallID: "live", Content: json.RawMessage(`"ok"`)},
	}}
	prompt, backfill, err := prepareToolTurn(req)
	if err != nil {
		t.Fatalf("prepareToolTurn: %v", err)
	}
	if prompt != "" {
		t.Fatalf("回填轮不应生成 prompt: %q", prompt)
	}
	if len(backfill) != 1 || backfill[0].ToolCallID != "live" {
		t.Fatalf("回填识别失败: %+v", backfill)
	}
}

// 宿主没有引擎时必须回 503：这是能力缺失，不是上游异常。
// 回 502 invalid_upstream_response 会把排查方向带偏。
func TestEngineUnavailableMapsTo503(t *testing.T) {
	for _, msg := range []string{"引擎不可用: stat failed", "未配置引擎路径"} {
		rec := httptest.NewRecorder()
		(&Server{}).chatMapEngineError(rec, errors.New(msg))
		if rec.Code != 503 {
			t.Fatalf("%q 应映射 503，实际 %d", msg, rec.Code)
		}
		var body map[string]map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		if body["error"]["code"] != "service_unavailable" {
			t.Fatalf("%q 的 code = %v", msg, body["error"]["code"])
		}
	}
}
