package api

import (
	"context"
	"encoding/json"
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
