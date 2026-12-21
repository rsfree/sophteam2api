package mcp

import (
	"encoding/json"
	"strings"
	"testing"
)

func newServer() *Server {
	return New("client_tools", []Tool{
		{
			Name:        "get_weather",
			Description: "查询城市天气",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}`),
		},
	})
}

func TestInitializeEchoesProtocolVersion(t *testing.T) {
	s := newServer()
	out, call := s.Handle([]byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"qodercli","version":"1.1.71"}}}`))
	if call != nil {
		t.Fatal("initialize 不应产生挂起调用")
	}
	var msg Message
	if err := json.Unmarshal(out, &msg); err != nil {
		t.Fatalf("解析响应: %v", err)
	}
	var res struct {
		ProtocolVersion string `json:"protocolVersion"`
		Capabilities    struct {
			Tools struct {
				ListChanged bool `json:"listChanged"`
			} `json:"tools"`
		} `json:"capabilities"`
		ServerInfo struct {
			Name string `json:"name"`
		} `json:"serverInfo"`
	}
	if err := json.Unmarshal(msg.Result, &res); err != nil {
		t.Fatalf("解析 result: %v", err)
	}
	if res.ProtocolVersion != "2025-11-25" {
		t.Fatalf("应回显客户端版本，实际 %q", res.ProtocolVersion)
	}
	if res.Capabilities.Tools.ListChanged {
		t.Fatal("listChanged 必须为 false：工具清单按请求注册，不推送变更通知")
	}
	if res.ServerInfo.Name != "client_tools" {
		t.Fatalf("serverInfo.name = %q", res.ServerInfo.Name)
	}
}

func TestToolsListPassesJSONSchemaThrough(t *testing.T) {
	s := newServer()
	out, _ := s.Handle([]byte(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`))
	var msg Message
	if err := json.Unmarshal(out, &msg); err != nil {
		t.Fatalf("解析: %v", err)
	}
	var res struct {
		Tools []struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			InputSchema json.RawMessage `json:"inputSchema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(msg.Result, &res); err != nil {
		t.Fatalf("解析 tools: %v", err)
	}
	if len(res.Tools) != 1 || res.Tools[0].Name != "get_weather" {
		t.Fatalf("工具清单异常: %+v", res.Tools)
	}
	// 关键：schema 必须逐字节透传，不能重排或改写（改了就与客户端声明不一致）
	var schema map[string]any
	if err := json.Unmarshal(res.Tools[0].InputSchema, &schema); err != nil {
		t.Fatalf("schema 不是合法 JSON: %v", err)
	}
	if schema["type"] != "object" {
		t.Fatalf("schema.type = %v", schema["type"])
	}
	if _, ok := schema["required"].([]any); !ok {
		t.Fatal("schema.required 丢失")
	}
}

func TestToolsCallSuspendsWithoutResponse(t *testing.T) {
	s := newServer()
	out, call := s.Handle([]byte(`{"jsonrpc":"2.0","id":"c1","method":"tools/call","params":{"name":"get_weather","arguments":{"city":"北京"}}}`))
	if out != nil {
		t.Fatalf("tools/call 不应立即响应，实际 %s", out)
	}
	if call == nil || call.Name != "get_weather" {
		t.Fatalf("应返回挂起调用: %+v", call)
	}
	if string(call.Arguments) != `{"city":"北京"}` {
		t.Fatalf("参数未透传: %s", call.Arguments)
	}
	if s.Pending() != 1 {
		t.Fatalf("挂起数 = %d，期望 1", s.Pending())
	}
}

func TestSettleProducesCallToolResult(t *testing.T) {
	s := newServer()
	_, call := s.Handle([]byte(`{"jsonrpc":"2.0","id":"c1","method":"tools/call","params":{"name":"get_weather","arguments":{}}}`))
	out := s.Settle(call.ID, []string{"晴 25C"}, false)

	var msg Message
	if err := json.Unmarshal(out, &msg); err != nil {
		t.Fatalf("解析: %v", err)
	}
	if string(msg.ID) != `"c1"` {
		t.Fatalf("id 未原样带回: %s", msg.ID)
	}
	if msg.Error != nil {
		t.Fatalf("不应是 JSON-RPC 错误: %+v", msg.Error)
	}
	var res struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(msg.Result, &res); err != nil {
		t.Fatalf("解析 result: %v", err)
	}
	if len(res.Content) != 1 || res.Content[0].Text != "晴 25C" {
		t.Fatalf("content 异常: %+v", res.Content)
	}
	if res.IsError {
		t.Fatal("isError 应为 false")
	}
	if s.Pending() != 0 {
		t.Fatalf("结算后挂起数应为 0，实际 %d", s.Pending())
	}
}

// 工具执行失败仍是协议层成功：否则引擎不会把错误当工具结果喂给模型。
func TestSettleErrorKeepsProtocolSuccess(t *testing.T) {
	s := newServer()
	_, call := s.Handle([]byte(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"get_weather","arguments":{}}}`))
	out := s.Settle(call.ID, []string{"命令失败：权限不足"}, true)

	var msg Message
	if err := json.Unmarshal(out, &msg); err != nil {
		t.Fatalf("解析: %v", err)
	}
	if msg.Error != nil {
		t.Fatalf("执行失败不能回 JSON-RPC error: %+v", msg.Error)
	}
	var res map[string]any
	_ = json.Unmarshal(msg.Result, &res)
	if res["isError"] != true {
		t.Fatalf("isError 应为 true，实际 %v", res["isError"])
	}
}

func TestUnknownMethodAndParseError(t *testing.T) {
	s := newServer()

	out, _ := s.Handle([]byte(`{"jsonrpc":"2.0","id":3,"method":"resources/list"}`))
	var msg Message
	_ = json.Unmarshal(out, &msg)
	if msg.Error == nil || msg.Error.Code != CodeMethodNotFound {
		t.Fatalf("未知方法应回 -32601，实际 %+v", msg.Error)
	}

	out, _ = s.Handle([]byte(`oops`))
	msg = Message{}
	_ = json.Unmarshal(out, &msg)
	if msg.Error == nil || msg.Error.Code != CodeParseError {
		t.Fatalf("非法 JSON 应回 -32700，实际 %+v", msg.Error)
	}
}

func TestNotificationGetsNoResponse(t *testing.T) {
	s := newServer()
	out, call := s.Handle([]byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	if out != nil || call != nil {
		t.Fatalf("通知不应产生响应: out=%s call=%+v", out, call)
	}
}

func TestNormalizeDropsUnnamedAndFillsSchema(t *testing.T) {
	s := New("x", []Tool{
		{Name: "", Description: "无名"},
		{Name: "no_schema"},
		{Name: "invalid", InputSchema: json.RawMessage(`{`)},
		{Name: "array", InputSchema: json.RawMessage(`[]`)},
		{Name: "null", InputSchema: json.RawMessage(`null`)},
	})
	tools := s.Tools()
	if len(tools) != 1 {
		t.Fatalf("应只保留 1 个工具，实际 %d", len(tools))
	}
	if !strings.Contains(string(tools[0].InputSchema), `"type":"object"`) {
		t.Fatalf("空 schema 应补成 object: %s", tools[0].InputSchema)
	}
}

func TestCloseRejectsAllPending(t *testing.T) {
	s := newServer()
	_, c1 := s.Handle([]byte(`{"jsonrpc":"2.0","id":"a","method":"tools/call","params":{"name":"get_weather","arguments":{}}}`))
	_, c2 := s.Handle([]byte(`{"jsonrpc":"2.0","id":"b","method":"tools/call","params":{"name":"get_weather","arguments":{}}}`))
	if c1 == nil || c2 == nil || s.Pending() != 2 {
		t.Fatalf("应有 2 个挂起，实际 %d", s.Pending())
	}
	outs := s.Close("session closed")
	if len(outs) != 2 {
		t.Fatalf("Close 应为每个挂起回错误，实际 %d", len(outs))
	}
	for _, o := range outs {
		var m Message
		_ = json.Unmarshal(o, &m)
		if m.Error == nil {
			t.Fatalf("Close 响应应为错误: %s", o)
		}
	}
	// 关闭后新调用立即失败，不能挂起
	out, call := s.Handle([]byte(`{"jsonrpc":"2.0","id":"c","method":"tools/call","params":{"name":"get_weather","arguments":{}}}`))
	if call != nil || out == nil {
		t.Fatal("关闭后的 tools/call 应直接回错误")
	}
}

func TestSettleByNameRejectsAmbiguous(t *testing.T) {
	s := newServer()
	s.Handle([]byte(`{"jsonrpc":"2.0","id":"a","method":"tools/call","params":{"name":"get_weather","arguments":{}}}`))
	s.Handle([]byte(`{"jsonrpc":"2.0","id":"b","method":"tools/call","params":{"name":"get_weather","arguments":{}}}`))
	if _, err := s.SettleByName("get_weather", []string{"x"}, false); err == nil {
		t.Fatal("同名并发调用必须报歧义，不能猜")
	}
}
