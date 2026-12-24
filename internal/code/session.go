package code

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rsfree/sophteam2api/internal/codepool"
	"github.com/rsfree/sophteam2api/internal/mcp"
)

// Session 是一次支持客户端工具调用的长会话。
//
// 与 Stream 的三点差异决定了它必须独立存在：
//   - initialize 里注册内嵌 MCP server，引擎才会把工具调用回调过来；
//   - tools/call 挂起而不自动回复，经 Calls 交给调用方，Respond 回填后引擎才继续；
//   - 收到 result 不关闭 stdin：同一会话还要接下一轮工具结果。
//
// 生命周期由调用方负责：拿到工具调用后必须 Respond 或 Close，
// 否则引擎会一直等一个不会来的响应。
type Session struct {
	Events <-chan []byte
	Errs   <-chan error
	// Calls 是引擎发起、等待调用方执行的工具调用。
	Calls <-chan mcp.Call

	runner     *Runner
	ctx        context.Context
	cancel     context.CancelFunc
	cmd        *exec.Cmd
	stdin      io.WriteCloser
	stdinMu    sync.Mutex
	payloadDir string
	srv        *mcp.Server

	mu     sync.Mutex
	outer  map[string]string // MCP JSON-RPC id → control_request 的 request_id
	closed bool
	done   chan struct{}
	// pick 是选号槽：记录本会话绑定的 Code 池账号（创建时轮询选中并 pin 住，
	// 该账号不可用时换下一个并更新）。请求日志 / 面板据此展示「用了哪个号」。
	pick *codepool.PickSlot
}

// Pick 返回本会话的选号槽（供请求日志/面板读取当前绑定账号）；nil 安全。
func (s *Session) Pick() *codepool.PickSlot {
	if s == nil {
		return nil
	}
	return s.pick
}

// RunSession 启动一次带 MCP 工具能力的会话。调用方负责 Close。
func (r *Runner) RunSession(ctx context.Context, req Request) (*Session, error) {
	if r.cfg.EnginePath == "" {
		return nil, fmt.Errorf("未配置引擎路径")
	}
	if _, err := os.Stat(r.cfg.EnginePath); err != nil {
		return nil, fmt.Errorf("引擎不可用: %w", err)
	}
	if r.cfg.SAT == nil || !r.cfg.SAT.LoggedIn() {
		return nil, fmt.Errorf("未登录：需先完成设备授权")
	}

	timeoutCtx, cancel := context.WithTimeout(ctx, r.cfg.Timeout)
	pickCtx, pickSlot := codepool.EnsurePickSlot(timeoutCtx)
	if _, _, err := r.cfg.SAT.SATExpiring(pickCtx); err != nil {
		cancel()
		return nil, fmt.Errorf("签发 SAT 失败: %w", err)
	}

	payloadDir, err := os.MkdirTemp("", "sophteam-code-*")
	if err != nil {
		cancel()
		return nil, err
	}
	payloadPath := filepath.Join(payloadDir, "payload.json")
	payload := []byte(`{"type":"serviceAccount","serviceAccountTokenProvider":"host"}`)
	if err := os.WriteFile(payloadPath, payload, 0o600); err != nil {
		os.RemoveAll(payloadDir)
		cancel()
		return nil, err
	}

	model := firstNonEmpty(req.Model, r.cfg.DefaultModel)
	workDir := firstNonEmpty(req.WorkDir, r.DefaultWorkDir())
	mode := firstNonEmpty(req.PermissionMode, r.cfg.PermissionMode)

	// 内嵌 MCP server 名：引擎侧工具名是 mcp__<name>__<tool>。
	name := req.MCPServerName
	if name == "" {
		name = "client_tools"
	}

	// 诊断期把 config-dir 固定在持久位置，便于查看引擎自身日志。
	configDir := filepath.Join(payloadDir, "config")
	if d := os.Getenv("SOPHTEAM_ENGINE_CONFIG_DIR"); d != "" {
		configDir = d
	}

	args := []string{
		"--print",
		"--output-format", "stream-json",
		"--input-format", "stream-json",
		"--cwd", workDir,
		"--config-dir", configDir,
		"--permission-mode", mode,
	}
	if model != "" {
		args = append(args, "--model", model)
	}
	// 与 Stream 对齐：RunSession 也必须套用系统提示覆盖与内置工具禁用策略。
	// 否则生产配置的 SOPHTEAM_CODE_SYSTEM_PROMPT / SOPHTEAM_CODE_DISABLE_TOOLS 只作用于
	// 普通路径，工具协商路径会走引擎默认 agent 人设并暴露全部内置工具（实测同一 prompt
	// 的 prompt_tokens 从 ~1.3K 涨到 ~22K）。
	args = append(args, systemPromptArgs(req, r.cfg)...)
	if req.DisableTools || r.cfg.DisableTools {
		args = append(args, "--tools", "")
	}
	args = append(args, thinkingArgs(req.Thinking, req.ThinkingBudget, req.ReasoningEffort)...)
	args = append(args, limitArgs(r.cfg)...)
	// MCP 工具要显式放行：dont_ask 模式下未列入 --allowed-tools 的工具
	// 会被判为「需要审批但无法弹窗」而直接拒绝。
	for _, t := range req.MCPTools {
		args = append(args, "--allowed-tools", "mcp__"+name+"__"+t.Name)
	}
	if req.SessionID != "" {
		args = append(args, "--session-id", req.SessionID)
	}

	cmd := exec.CommandContext(pickCtx, r.cfg.EnginePath, args...)
	cmd.Dir = workDir
	cmd.Env = engineEnv(payloadPath, os.Environ())

	stdin, err := cmd.StdinPipe()
	if err != nil {
		os.RemoveAll(payloadDir)
		cancel()
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		os.RemoveAll(payloadDir)
		cancel()
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		os.RemoveAll(payloadDir)
		cancel()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		os.RemoveAll(payloadDir)
		cancel()
		return nil, err
	}

	s := &Session{
		runner:     r,
		ctx:        pickCtx,
		cancel:     cancel,
		cmd:        cmd,
		stdin:      stdin,
		payloadDir: payloadDir,
		outer:      map[string]string{},
		done:       make(chan struct{}),
		pick:       pickSlot,
	}

	// 注册工具：即便为空也建 server，避免调用方拿到 nil。
	s.srv = mcp.New(name, req.MCPTools)

	// 协议要求先 initialize，收到成功响应后才能发用户消息。
	initID := "init-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	initReq := map[string]any{
		"type":       "control_request",
		"request_id": initID,
		"request": map[string]any{
			"type":                           "initialize",
			"modelPolicyProvider":            false,
			"supportsCatalogReadyInitialize": true,
			"supportsAvailableModelsUpdate":  true,
			"supportsCommandsChanged":        true,
			"initializeTimeoutMs":            15000,
		},
	}
	if len(req.MCPTools) > 0 {
		inner := initReq["request"].(map[string]any)
		// type=sdk 表示 server 跑在宿主进程内，消息走 control_request{mcp_message}。
		inner["mcpServers"] = map[string]any{
			name: map[string]any{"type": "sdk", "name": name},
		}
		// 必须同时声明在 sdkMcpServers 里，引擎才会把它当进程内 server 路由过来。
		inner["sdkMcpServers"] = []string{name}
	}
	rawInit, _ := json.Marshal(initReq)
	s.write(rawInit)

	sendPrompt := func() {
		msg, _ := json.Marshal(map[string]any{
			"type":               "user",
			"parent_tool_use_id": nil,
			"message": map[string]any{
				"role":    "user",
				"content": contentBlocks(req.Prompt, req.Images),
			},
		})
		s.write(msg)
	}

	events := make(chan []byte, 64)
	calls := make(chan mcp.Call)
	errs := make(chan error, 1)
	s.Events = events
	s.Calls = calls
	s.Errs = errs

	var stderrBuf strings.Builder
	var mu sync.Mutex
	go func() {
		sc := bufio.NewScanner(stderr)
		sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
		for sc.Scan() {
			t := sc.Text()
			if strings.Contains(t, "mcp") || strings.Contains(t, "MCP") {
				r.cfg.Logf("[engine] %s", truncate(t, 500))
			}
			mu.Lock()
			if stderrBuf.Len() < 8<<10 {
				stderrBuf.WriteString(t)
				stderrBuf.WriteByte('\n')
			}
			mu.Unlock()
		}
	}()

	var initOnce sync.Once
	initFail := time.AfterFunc(25*time.Second, func() {
		initOnce.Do(func() {
			r.cfg.Logf("[code] session initialize 超时，终止引擎")
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
		})
	})

	go func() {
		defer close(s.done)
		defer initFail.Stop()
		defer close(events)
		defer close(calls)
		defer os.RemoveAll(payloadDir)
		defer cancel()

		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 0, 256<<10), 8<<20)
		for sc.Scan() {
			line := append([]byte(nil), sc.Bytes()...)

			if reply, call, handled := s.handleControl(line); handled {
				if call != nil {
					select {
					case calls <- *call:
					case <-timeoutCtx.Done():
						errs <- timeoutCtx.Err()
						return
					}
					continue
				}
				if reply != nil {
					s.write(reply)
				}
				continue
			}

			if done, ok := handledInit(line, initID); ok {
				if done {
					initFail.Stop()
					initOnce.Do(func() {
						// initialize 响应到达时引擎的 mainToolRegistry 可能尚未 attach，
						// 此时注册会被静默跳过（warn: called before main registries were attached）。
						// 用官方运行期接口 mcp_set_servers 在 registry 就绪后再注册一次。
						if len(req.MCPTools) > 0 {
							setReq, _ := json.Marshal(map[string]any{
								"type":       "control_request",
								"request_id": "mcpset-" + strconv.FormatInt(time.Now().UnixNano(), 36),
								"request": map[string]any{
									"type": "mcp_set_servers",
									"servers": map[string]any{
										name: map[string]any{"type": "sdk", "name": name},
									},
								},
							})
							s.write(setReq)
						}
						sendPrompt()
					})
				}
				continue
			}

			// 诊断：MCP 注册结果只打 name/status，避免把工具 schema 写进日志。
			if len(req.MCPTools) > 0 && strings.Contains(string(line), `"subtype":"init"`) {
				var init struct {
					MCPServers []struct {
						Name   string `json:"name"`
						Status string `json:"status"`
					} `json:"mcp_servers"`
				}
				if json.Unmarshal(line, &init) == nil {
					r.cfg.Logf("[code] mcp_servers=%v", init.MCPServers)
				}
			}

			// 与 Stream 的关键差异：result 之后不关 stdin，
			// 否则引擎退出，下一轮工具结果就无处可写。
			select {
			case events <- line:
			case <-timeoutCtx.Done():
				_ = cmd.Process.Kill()
				errs <- timeoutCtx.Err()
				return
			}
		}

		werr := cmd.Wait()
		mu.Lock()
		tail := strings.TrimSpace(stderrBuf.String())
		mu.Unlock()
		if werr != nil {
			if tail != "" {
				errs <- fmt.Errorf("引擎退出: %w; stderr: %s", werr, truncate(tail, 600))
			} else {
				errs <- fmt.Errorf("引擎退出: %w", werr)
			}
			return
		}
		errs <- nil
	}()

	return s, nil
}

// handleControl 处理引擎的控制请求。
// 第三个返回值表示「已接管，调用方不要再当普通事件处理」。
func (s *Session) handleControl(line []byte) (reply []byte, call *mcp.Call, handled bool) {
	var req struct {
		Type      string `json:"type"`
		RequestID string `json:"request_id"`
		Request   struct {
			Subtype    string          `json:"subtype"`
			Type       string          `json:"type"`
			ServerName string          `json:"server_name"`
			Message    json.RawMessage `json:"message"`
		} `json:"request"`
	}
	if json.Unmarshal(line, &req) != nil || req.Type != "control_request" {
		return nil, nil, false
	}
	sub := req.Request.Subtype
	if sub == "" {
		sub = req.Request.Type
	}
	if sub != "mcp_message" {
		out, ok := s.runner.answerControl(s.ctx, line)
		return out, nil, ok
	}

	mcpOut, pending := s.srv.Handle(req.Request.Message)
	if pending != nil {
		// 记下外层 id：MCP 响应要包回同一个 control_request 才算配对。
		s.mu.Lock()
		s.outer[string(pending.ID)] = req.RequestID
		s.mu.Unlock()
		return nil, pending, true
	}
	if mcpOut == nil {
		// MCP 通知按规范无需响应，但引擎的传输层对每条 control_request 都
		// await 一个 control_response：不回会让 registerSdkMcpClients 永久挂起，
		// 表现为请求超时且没有任何错误日志。必须回一个空 mcp_response。
		return controlMcpResponse(req.RequestID, []byte("null")), nil, true
	}
	return controlMcpResponse(req.RequestID, mcpOut), nil, true
}

// controlMcpResponse 组装 mcp_message 的控制响应。
//
// 字段名必须是 mcp_response 而不是 response：引擎侧校验写死为
// `if (!("mcp_response" in de)) throw Error("missing mcp_response")`，
// 用错名字会在 registerSdkMcpClients 阶段被静默跳过，
// 表现为「工具注册后引擎仍说没有该工具」。
func controlMcpResponse(id string, payload []byte) []byte {
	out, _ := json.Marshal(map[string]any{
		"type": "control_response",
		"response": map[string]any{
			"subtype":    "success",
			"request_id": id,
			// 必须在 response.response 里面：引擎侧拿到的解析值是
			// ControlSuccessResponse.response（一个 Record），再从中取 mcp_response。
			// 与 subtype 平级会得到 "missing mcp_response"，连接被标记 failed。
			"response": map[string]any{"mcp_response": json.RawMessage(payload)},
		},
	})
	return out
}

// Respond 回填一次工具调用的结果，引擎收到后继续推理。
func (s *Session) Respond(mcpID json.RawMessage, texts []string, isError bool) error {
	s.mu.Lock()
	outerID, ok := s.outer[string(mcpID)]
	delete(s.outer, string(mcpID))
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return fmt.Errorf("会话已关闭")
	}
	if !ok {
		return fmt.Errorf("未找到工具调用 %s 的控制请求 id", string(mcpID))
	}
	s.write(controlMcpResponse(outerID, s.srv.Settle(mcpID, texts, isError)))
	return nil
}

// PendingTools 返回尚未回填的工具调用数。
func (s *Session) PendingTools() int { return s.srv.Pending() }

// SendUser 在同一会话里追加一条用户消息，用于多轮对话复用引擎上下文。
//
// 只在上一轮已经以 result 收尾、且调用方已读完该轮事件后调用；引擎会在
// 既有上下文后继续生成，保持历史前缀不变，从而命中上游 prompt cache。
func (s *Session) SendUser(prompt string, images []ImageBlock) error {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return fmt.Errorf("会话已关闭")
	}
	msg, err := json.Marshal(map[string]any{
		"type":               "user",
		"parent_tool_use_id": nil,
		"message": map[string]any{
			"role":    "user",
			"content": contentBlocks(prompt, images),
		},
	})
	if err != nil {
		return err
	}
	s.stdinMu.Lock()
	defer s.stdinMu.Unlock()
	if _, err := s.stdin.Write(append(msg, '\n')); err != nil {
		return err
	}
	return nil
}

// Close 结束会话：把所有挂起的工具调用回错误，避免引擎挂死，然后关 stdin。
func (s *Session) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	pending := make(map[string]string, len(s.outer))
	for k, v := range s.outer {
		pending[k] = v
	}
	s.outer = map[string]string{}
	s.mu.Unlock()

	for mcpID, outerID := range pending {
		out := s.srv.Cancel(json.RawMessage(mcpID), "session closed")
		s.write(controlMcpResponse(outerID, out))
	}

	s.stdinMu.Lock()
	_ = s.stdin.Close()
	s.stdinMu.Unlock()
	s.cancel()
	<-s.done
}

// Wait 等引擎退出（Close 或 ctx 取消后）。
func (s *Session) Wait() { <-s.done }

// Alive 报告引擎会话是否仍在运行。
func (s *Session) Alive() bool {
	select {
	case <-s.done:
		return false
	default:
		return true
	}
}

func (s *Session) write(line []byte) {
	s.stdinMu.Lock()
	defer s.stdinMu.Unlock()
	if _, err := s.stdin.Write(append(line, '\n')); err != nil {
		s.runner.cfg.Logf("[code] 写 stdin 失败: %v", err)
	}
}
