// Package mcp 实现 MCP server 侧的 JSON-RPC 协议，
// 用于把调用方（OpenAI 兼容客户端）声明的工具暴露给 SophCode 引擎。
//
// 三个设计取舍：
//
//  1. 工具定义用 JSON Schema，与 OpenAI 的 tools[].function.parameters 完全同构，
//     直接透传，不做 Zod / JSON Schema 互转。官方 SDK 的 createSdkMcpServer 用
//     Zod，是因为 TypeScript 侧要类型推导；我们只要线格式，没必要引入 schema 生成器。
//
//  2. tools/call 不在这里执行，而是挂起并交给上层。这是「客户端主导的
//     function calling」与「引擎自执行工具」的分界点：挂起的调用必须在客户端
//     执行完并通过下一次请求回填后，才用 Settle 结束，引擎才继续往下推理。
//
//  3. 只实现 tools 能力。resources / prompts 一律回 method not found，
//     避免声明了做不到的能力让引擎发起无用请求。
package mcp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
)

// DefaultProtocolVersion 在客户端未声明版本时使用。
// 客户端声明了版本时回显客户端值——MCP 规范要求 server 回自己支持的版本，
// 但引擎侧的协商行为未实测，回显的兼容性最好。
const DefaultProtocolVersion = "2025-06-18"

// JSON-RPC 2.0 标准错误码。
const (
	CodeParseError     = -32700
	CodeInvalidRequest = -32600
	CodeMethodNotFound = -32601
	CodeInvalidParams  = -32602
	CodeInternalError  = -32603
)

// Tool 是暴露给模型的工具定义。
// InputSchema 必须是 JSON Schema 对象，与 OpenAI tools[].function.parameters 同构。
type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

// Message 是 JSON-RPC 2.0 消息（请求、响应、通知共用）。
type Message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *Error          `json:"error,omitempty"`
}

// Error 是 JSON-RPC 错误体。
type Error struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// Call 是一次待执行的工具调用。
// ID 是引擎给的 JSON-RPC id，必须原样带回响应，否则引擎无法配对。
type Call struct {
	ID        json.RawMessage
	Name      string
	Arguments json.RawMessage
}

// Server 处理引擎发来的 MCP 消息。
//
// 并发安全：引擎可能并发发起多个 tools/call（annotations.readOnlyHint 的工具
// 允许并发调度），故 pending 表加锁。
type Server struct {
	name    string
	version string

	mu      sync.Mutex
	tools   []Tool
	pending map[string]*Call
	closed  bool
}

// New 构造 server。name 会出现在 serverInfo 里，也是引擎侧工具名的前缀
// （mcp__<name>__<tool>）。
func New(name string, tools []Tool) *Server {
	if name == "" {
		name = "client_tools"
	}
	s := &Server{
		name:    name,
		version: "1.0.0",
		pending: map[string]*Call{},
	}
	s.tools = normalizeTools(tools)
	return s
}

// normalizeTools 丢弃无名或 schema 非对象的工具，避免引擎侧注册失败。
func normalizeTools(in []Tool) []Tool {
	out := make([]Tool, 0, len(in))
	for _, t := range in {
		if t.Name == "" {
			continue
		}
		schema := bytes.TrimSpace(t.InputSchema)
		if len(schema) != 0 && (schema[0] != '{' || !json.Valid(schema)) {
			continue
		}
		if len(schema) == 0 {
			t.InputSchema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		out = append(out, t)
	}
	return out
}

// Name 返回 server 名。
func (s *Server) Name() string { return s.name }

// Tools 返回注册的工具副本。
func (s *Server) Tools() []Tool {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Tool, len(s.tools))
	copy(out, s.tools)
	return out
}

// Handle 处理一条来自引擎的消息。
//
// 返回值语义：
//   - out != nil：立即回给引擎；
//   - call != nil：这是一次 tools/call，out 为 nil，响应必须稍后由 Settle 给出。
//
// 通知（无 id）不回响应，返回 (nil, nil)。
func (s *Server) Handle(line []byte) (out []byte, call *Call) {
	var msg Message
	if err := json.Unmarshal(line, &msg); err != nil {
		return errorResponse(nil, CodeParseError, "invalid JSON"), nil
	}
	if msg.JSONRPC != "" && msg.JSONRPC != "2.0" {
		return errorResponse(msg.ID, CodeInvalidRequest, "unsupported jsonrpc version"), nil
	}
	// 没有 id 的是通知（如 notifications/initialized），按规范不回。
	if len(msg.ID) == 0 {
		return nil, nil
	}
	switch msg.Method {
	case "initialize":
		return s.handleInitialize(msg), nil
	case "tools/list":
		return s.handleList(msg), nil
	case "tools/call":
		return s.handleCall(msg)
	case "ping":
		return resultResponse(msg.ID, map[string]any{}), nil
	default:
		return errorResponse(msg.ID, CodeMethodNotFound, "method not found: "+msg.Method), nil
	}
}

func (s *Server) handleInitialize(msg Message) []byte {
	var p struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	_ = json.Unmarshal(msg.Params, &p)
	ver := p.ProtocolVersion
	if ver == "" {
		ver = DefaultProtocolVersion
	}
	return resultResponse(msg.ID, map[string]any{
		"protocolVersion": ver,
		"capabilities": map[string]any{
			// listChanged=false：工具清单在会话内不变（按请求注册），
			// 声明 true 会让引擎等待我们推送 notifications/tools/list_changed。
			"tools": map[string]any{"listChanged": false},
		},
		"serverInfo": map[string]any{"name": s.name, "version": s.version},
	})
}

func (s *Server) handleList(msg Message) []byte {
	s.mu.Lock()
	tools := make([]Tool, len(s.tools))
	copy(tools, s.tools)
	s.mu.Unlock()
	return resultResponse(msg.ID, map[string]any{"tools": tools})
}

func (s *Server) handleCall(msg Message) ([]byte, *Call) {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(msg.Params, &p); err != nil || p.Name == "" {
		return errorResponse(msg.ID, CodeInvalidParams, "tools/call requires name"), nil
	}
	args := p.Arguments
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage(`{}`)
	}
	call := &Call{ID: msg.ID, Name: p.Name, Arguments: args}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errorResponse(msg.ID, CodeInternalError, "server closed"), nil
	}
	s.pending[string(msg.ID)] = call
	s.mu.Unlock()
	return nil, call
}

// Settle 结束一次挂起的调用，生成回给引擎的 JSON-RPC 响应。
// isError 对应 MCP 的 CallToolResult.isError：为 true 表示工具执行失败，
// 但仍然是协议层成功（不能回 JSON-RPC error，否则引擎不会把错误喂给模型）。
func (s *Server) Settle(id json.RawMessage, texts []string, isError bool) []byte {
	s.mu.Lock()
	delete(s.pending, string(id))
	s.mu.Unlock()

	content := make([]map[string]any, 0, len(texts))
	for _, t := range texts {
		content = append(content, map[string]any{"type": "text", "text": t})
	}
	if len(content) == 0 {
		content = append(content, map[string]any{"type": "text", "text": ""})
	}
	res := map[string]any{"content": content}
	if isError {
		res["isError"] = true
	}
	return resultResponse(id, res)
}

// Cancel 取消一次挂起（客户端放弃或会话结束），回 error 让引擎立即收尾，
// 避免引擎一直等一个永远不会来的响应。
func (s *Server) Cancel(id json.RawMessage, reason string) []byte {
	s.mu.Lock()
	delete(s.pending, string(id))
	s.mu.Unlock()
	if reason == "" {
		reason = "tool call cancelled"
	}
	return errorResponse(id, CodeInternalError, reason)
}

// Pending 返回当前挂起的调用数量。
func (s *Server) Pending() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.pending)
}

// Close 关闭 server，并对所有挂起调用回错误。
func (s *Server) Close(reason string) [][]byte {
	s.mu.Lock()
	s.closed = true
	ids := make([]json.RawMessage, 0, len(s.pending))
	for _, c := range s.pending {
		ids = append(ids, c.ID)
	}
	s.pending = map[string]*Call{}
	s.mu.Unlock()

	out := make([][]byte, 0, len(ids))
	for _, id := range ids {
		out = append(out, errorResponse(id, CodeInternalError, reason))
	}
	return out
}

func resultResponse(id json.RawMessage, result any) []byte {
	raw, err := json.Marshal(result)
	if err != nil {
		return errorResponse(id, CodeInternalError, "encode result failed")
	}
	out, _ := json.Marshal(Message{JSONRPC: "2.0", ID: id, Result: raw})
	return out
}

func errorResponse(id json.RawMessage, code int, msg string) []byte {
	out, _ := json.Marshal(Message{JSONRPC: "2.0", ID: id, Error: &Error{Code: code, Message: msg}})
	return out
}

// ErrNoPending 表示要结算的调用不存在（已超时或已取消）。
var ErrNoPending = errors.New("mcp: no pending call")

// SettleByName 便捷方法：按工具名找唯一挂起调用并结算。
// 仅用于调试与单测——生产路径必须按 id 配对，同名并发调用会配错。
func (s *Server) SettleByName(name string, texts []string, isError bool) ([]byte, error) {
	s.mu.Lock()
	var found *Call
	for _, c := range s.pending {
		if c.Name != name {
			continue
		}
		if found != nil {
			s.mu.Unlock()
			return nil, fmt.Errorf("mcp: tool %q has multiple pending calls", name)
		}
		found = c
	}
	s.mu.Unlock()
	if found == nil {
		return nil, ErrNoPending
	}
	return s.Settle(found.ID, texts, isError), nil
}
