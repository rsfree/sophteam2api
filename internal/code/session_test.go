package code

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/rsfree/sophteam2api/internal/mcp"
)

type captureCloser struct{ buf bytes.Buffer }

func (c *captureCloser) Write(p []byte) (int, error) { return c.buf.Write(p) }
func (c *captureCloser) Close() error                { return nil }
func (c *captureCloser) text() string                { return c.buf.String() }

// newTestSession 构造一个不启动进程的会话，只测控制通道逻辑。
func newTestSession(t *testing.T, tools []mcp.Tool) (*Session, *captureCloser) {
	t.Helper()
	out := &captureCloser{}
	s := &Session{
		srv:    mcp.New("client_tools", tools),
		outer:  map[string]string{},
		stdin:  out,
		ctx:    context.Background(),
		runner: &Runner{cfg: Config{Logf: func(string, ...any) {}}},
	}
	return s, out
}

func weatherTool() []mcp.Tool {
	return []mcp.Tool{{
		Name:        "get_weather",
		Description: "查询城市天气",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}}}`),
	}}
}

func TestSessionHandlesMCPInitialize(t *testing.T) {
	s, out := newTestSession(t, weatherTool())
	line := `{"type":"control_request","request_id":"r1","request":{"subtype":"mcp_message","server_name":"client_tools","message":{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"qodercli"}}}}}`

	reply, call, handled := s.handleControl([]byte(line))
	if !handled || call != nil {
		t.Fatalf("initialize 应被接管且不挂起: handled=%v call=%+v", handled, call)
	}
	// 立即回复走返回值，不写 stdin
	if out.buf.Len() != 0 {
		t.Fatalf("不应直接写 stdin: %s", out.text())
	}
	var outer map[string]any
	if err := json.Unmarshal(reply, &outer); err != nil {
		t.Fatalf("解析外层响应: %v", err)
	}
	if outer["type"] != "control_response" {
		t.Fatalf("外层必须是 control_response，实际 %v", outer["type"])
	}
	resp := outer["response"].(map[string]any)
	if resp["request_id"] != "r1" {
		t.Fatalf("request_id 未配对: %v", resp["request_id"])
	}
	// 引擎侧要求 mcp_response 嵌在 ControlSuccessResponse.response 里。
	innerResp, ok := resp["response"].(map[string]any)
	if !ok {
		t.Fatalf("控制响应缺少内层 response: %v", resp)
	}
	inner, ok := innerResp["mcp_response"].(map[string]any)
	if !ok {
		t.Fatalf("控制响应必须带 mcp_response 字段: %v", resp)
	}
	// MCP 是标准 JSON-RPC：结果包在 result 里，不是平铺。
	result, ok := inner["result"].(map[string]any)
	if !ok {
		t.Fatalf("MCP 响应缺少 result: %v", inner)
	}
	if result["protocolVersion"] != "2025-11-25" {
		t.Fatalf("MCP 响应未包裹: %v", result)
	}
}

func TestSessionSuspendsToolCallThenResponds(t *testing.T) {
	s, out := newTestSession(t, weatherTool())
	callLine := `{"type":"control_request","request_id":"r2","request":{"subtype":"mcp_message","server_name":"client_tools","message":{"jsonrpc":"2.0","id":"c1","method":"tools/call","params":{"name":"get_weather","arguments":{"city":"北京"}}}}}`

	reply, call, handled := s.handleControl([]byte(callLine))
	if !handled {
		t.Fatal("tools/call 应被接管")
	}
	if reply != nil {
		t.Fatalf("tools/call 不能立即回复，实际 %s", reply)
	}
	if call == nil || call.Name != "get_weather" {
		t.Fatalf("应返回挂起调用: %+v", call)
	}
	if string(call.Arguments) != `{"city":"北京"}` {
		t.Fatalf("参数未透传: %s", call.Arguments)
	}
	if s.PendingTools() != 1 {
		t.Fatalf("挂起数 = %d", s.PendingTools())
	}

	if err := s.Respond(call.ID, []string{"晴 25C"}, false); err != nil {
		t.Fatalf("Respond: %v", err)
	}
	if s.PendingTools() != 0 {
		t.Fatalf("回填后挂起数应为 0，实际 %d", s.PendingTools())
	}

	written := out.text()
	if !strings.Contains(written, `"request_id":"r2"`) {
		t.Fatalf("回填必须复用外层 request_id: %s", written)
	}
	if !strings.Contains(written, "晴 25C") {
		t.Fatalf("工具结果未写入: %s", written)
	}
}

// MCP 通知按规范无需响应，但引擎传输层对每条 control_request 都等响应：
// 不回会让注册永久挂起（实测表现为 120s 超时且无错误日志）。
func TestSessionMCPNotificationStillReplies(t *testing.T) {
	s, out := newTestSession(t, weatherTool())
	line := `{"type":"control_request","request_id":"r3","request":{"subtype":"mcp_message","server_name":"client_tools","message":{"jsonrpc":"2.0","method":"notifications/initialized"}}}`
	reply, call, handled := s.handleControl([]byte(line))
	if !handled || call != nil {
		t.Fatalf("通知应被接管且不挂起: handled=%v call=%+v", handled, call)
	}
	if reply == nil {
		t.Fatal("通知也必须回控制响应，否则引擎传输层会永久等待")
	}
	var outer map[string]any
	if err := json.Unmarshal(reply, &outer); err != nil {
		t.Fatalf("解析响应: %v", err)
	}
	resp := outer["response"].(map[string]any)
	inner := resp["response"].(map[string]any)
	if _, ok := inner["mcp_response"]; !ok {
		t.Fatalf("必须带 mcp_response 占位: %v", resp)
	}
	if out.buf.Len() != 0 {
		t.Fatalf("应走返回值而非直写 stdin: %s", out.text())
	}
}

// 非 mcp_message 的控制请求仍由通用逻辑处理，未支持的类型回错误而不是挂住。
func TestSessionFallsBackToRunnerControl(t *testing.T) {
	s, _ := newTestSession(t, nil)
	line := `{"type":"control_request","request_id":"r4","request":{"subtype":"something_else"}}`
	reply, call, handled := s.handleControl([]byte(line))
	if !handled || call != nil {
		t.Fatalf("应由通用逻辑接管: handled=%v", handled)
	}
	var outer map[string]any
	_ = json.Unmarshal(reply, &outer)
	resp := outer["response"].(map[string]any)
	if resp["subtype"] != "error" {
		t.Fatalf("未支持的 subtype 应回错误，实际 %v", resp["subtype"])
	}
}

// 普通事件流不能被当成控制请求吞掉。
func TestSessionPassesNormalEventsThrough(t *testing.T) {
	s, _ := newTestSession(t, nil)
	for _, line := range []string{
		`{"type":"assistant","message":{"content":[{"type":"text","text":"hi"}]}}`,
		`{"type":"result","is_error":false}`,
		`not-json`,
	} {
		if _, _, handled := s.handleControl([]byte(line)); handled {
			t.Fatalf("不应接管普通事件: %s", line)
		}
	}
}

func TestSessionRespondUnknownIDFails(t *testing.T) {
	s, _ := newTestSession(t, nil)
	if err := s.Respond(json.RawMessage(`"nope"`), []string{"x"}, false); err == nil {
		t.Fatal("未知 id 必须报错，不能静默丢掉结果")
	}
}
