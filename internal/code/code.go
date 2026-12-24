// Package code 把官方的 SophCode 引擎（qodercli）包装成本地 HTTP 可驱动的编码代理。
//
// 引擎本身是 Qoder CLI，接受 stream-json 输入输出；凭证走「服务账号」载荷文件：
//
//	{"type":"serviceAccount","serviceAccountKey":"<SAT>"}
//
// 其中 SAT 由 sat.Service 从 SophNet 租约签发。这条链路与客户端 Sophcode 页签
// 完全一致，消耗的是 SOPHTEAM_CODE 额度（100 元赠金），不需要充值、也不需要 stkp。
package code

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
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

// Config 引擎运行参数。
type Config struct {
	EnginePath     string
	DefaultWorkDir string
	DefaultModel   string
	PermissionMode string
	// ClearSystemPrompt / SystemPrompt 控制引擎自带人设是否被覆盖。
	ClearSystemPrompt bool
	SystemPrompt      string
	// DisableTools 禁用引擎内置工具（--tools ""），纯聊天场景可显著降延迟。
	DisableTools bool
	// ContextWindow 非 0 时给引擎传 --context-window <n>；默认 0 = 不传（引擎默认窗口
	// 因模型而异），生产默认拉满到 1M（见 DefaultContextWindow / windows.go）。
	ContextWindow int
	// MaxOutputTokens 非 0 时通过 --settings 的 model.preferences.<alias>.maxTokens
	// 下发每轮输出上限；默认 0 = 不传（引擎按模型目录 maxOutputTokens=32000）。
	// 注意：引擎 1.1.71 的 --max-output-tokens CLI flag 是死参数（不进主请求），
	// 唯一生效路径是 settings 偏好（见 limitArgs / outputLimitSettings）。
	MaxOutputTokens int
	Timeout         time.Duration
	SAT             SATProvider
	Logf            func(string, ...any)
}

// SATProvider 是引擎取 SAT 令牌的最小接口：*sat.Service（单账号）与
// *codepool.Pool（多账号 Code 池）都实现它。
type SATProvider interface {
	LoggedIn() bool
	SAT(ctx context.Context) (string, error)
	SATExpiring(ctx context.Context) (string, int64, error)
}

// Runner 负责拉起引擎并转发事件流。
type Runner struct {
	cfg Config
}

// New 构造 Runner。
func New(cfg Config) *Runner {
	if cfg.PermissionMode == "" {
		cfg.PermissionMode = "dont_ask"
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 30 * time.Minute
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	return &Runner{cfg: cfg}
}

func (r *Runner) DefaultModel() string { return strings.TrimSpace(r.cfg.DefaultModel) }

func (r *Runner) DefaultWorkDir() string { return firstNonEmpty(r.cfg.DefaultWorkDir, "/tmp") }

// Request 一次编码任务。
type Request struct {
	Prompt         string `json:"prompt"`
	Model          string `json:"model,omitempty"`
	WorkDir        string `json:"workdir,omitempty"`
	SessionID      string `json:"session_id,omitempty"`
	Resume         bool   `json:"resume,omitempty"`
	PermissionMode string `json:"permission_mode,omitempty"`
	// SystemPrompt 非空时替换引擎默认系统提示。
	SystemPrompt string `json:"system_prompt,omitempty"`
	// ClearSystemPrompt 为真时传 --system-prompt ""，抹掉引擎自带的
	// Qoder 编码代理人设（模型便不再自称 Qoder 编程助手）。
	ClearSystemPrompt bool `json:"clear_system_prompt,omitempty"`
	// DisableTools 为真时传 --tools ""，禁用引擎全部内置工具。
	// 纯聊天场景下这样做能省掉引擎主动扫描工作区的开销（实测有一轮因此
	// 花了 104s），客户端声明的 MCP 工具不受影响。
	DisableTools bool `json:"disable_tools,omitempty"`
	// Thinking 是思考模式：auto / adaptive / enabled / disabled
	// （引擎 --thinking 的四个合法值）。
	Thinking string `json:"thinking,omitempty"`
	// ThinkingBudget 是固定思考 token 预算，引擎侧隐含 thinking=enabled。
	ThinkingBudget int `json:"thinking_budget,omitempty"`
	// ReasoningEffort 是思考强度档位：low / medium / high / max
	// （SDK 的 EffortLevel；max 为本引擎独有，OpenAI 只到 high）。
	ReasoningEffort string `json:"reasoning_effort,omitempty"`

	// Images 是随提示一起下发的图片块。引擎协议支持 base64 与 url 两种源
	// （见 SDK 的 ImageContentBlock），因此不需要落盘成附件再传 --attachment。
	Images []ImageBlock `json:"-"`

	// MCPTools 是要暴露给引擎的客户端工具。非空时会话注册一个内嵌 MCP server，
	// 引擎通过 control_request{mcp_message} 回调本进程执行——由客户端决定结果。
	MCPTools []mcp.Tool `json:"-"`
	// MCPServerName 是内嵌 server 名，会出现在引擎侧工具名前缀 mcp__<name>__<tool>。
	MCPServerName string `json:"-"`
}

// Stream 启动一次任务，返回引擎逐行 JSON 事件。
// 调用方从 ch 读取，errCh 只会收到一个终态错误（正常结束时为 nil）。
func (r *Runner) Stream(ctx context.Context, req Request) (<-chan []byte, <-chan error, error) {
	if strings.TrimSpace(req.Prompt) == "" {
		return nil, nil, fmt.Errorf("prompt 不能为空")
	}
	if r.cfg.EnginePath == "" {
		return nil, nil, fmt.Errorf("未配置引擎路径")
	}
	if _, err := os.Stat(r.cfg.EnginePath); err != nil {
		return nil, nil, fmt.Errorf("引擎不可用: %w", err)
	}
	if r.cfg.SAT == nil || !r.cfg.SAT.LoggedIn() {
		return nil, nil, fmt.Errorf("未登录：需先完成设备授权")
	}

	timeoutCtx, cancel := context.WithTimeout(ctx, r.cfg.Timeout)
	// 选号槽随请求/会话存活：Stream 第一次取 SAT 时轮询选中账号，之后同一请求的
	// fetch_service_account_token 续签沿用它（调用方也可传入自己的槽读取选中结果）。
	pickCtx, _ := codepool.EnsurePickSlot(timeoutCtx)

	if _, _, err := r.cfg.SAT.SATExpiring(pickCtx); err != nil {
		cancel()
		return nil, nil, fmt.Errorf("签发 SAT 失败: %w", err)
	}

	payloadDir, err := os.MkdirTemp("", "sophteam-code-*")
	if err != nil {
		cancel()
		return nil, nil, err
	}
	payloadPath := filepath.Join(payloadDir, "payload.json")
	// host 回调模式：引擎在运行中通过 control_request 向本进程索要短期凭证，
	// 这样 SAT 可以按需续签，不需要把长效密钥写进文件。
	payload := []byte(`{"type":"serviceAccount","serviceAccountTokenProvider":"host"}`)
	if err := os.WriteFile(payloadPath, payload, 0o600); err != nil {
		os.RemoveAll(payloadDir)
		cancel()
		return nil, nil, err
	}

	model := firstNonEmpty(req.Model, r.cfg.DefaultModel)
	workDir := firstNonEmpty(req.WorkDir, r.DefaultWorkDir())
	mode := firstNonEmpty(req.PermissionMode, r.cfg.PermissionMode)

	args := []string{
		"--print",
		"--output-format", "stream-json",
		"--input-format", "stream-json",
		"--cwd", workDir,
		"--config-dir", filepath.Join(payloadDir, "config"),
		"--permission-mode", mode,
	}
	if model != "" {
		args = append(args, "--model", model)
	}
	args = append(args, systemPromptArgs(req, r.cfg)...)
	if req.DisableTools || r.cfg.DisableTools {
		args = append(args, "--tools", "")
	}
	args = append(args, thinkingArgs(req.Thinking, req.ThinkingBudget, req.ReasoningEffort)...)
	args = append(args, limitArgs(r.cfg)...)
	if req.SessionID != "" {
		if req.Resume {
			args = append(args, "--resume", req.SessionID)
		} else {
			args = append(args, "--session-id", req.SessionID)
		}
	}

	cmd := exec.CommandContext(pickCtx, r.cfg.EnginePath, args...)
	cmd.Dir = workDir
	cmd.Env = engineEnv(payloadPath, os.Environ())

	stdin, err := cmd.StdinPipe()
	if err != nil {
		os.RemoveAll(payloadDir)
		cancel()
		return nil, nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		os.RemoveAll(payloadDir)
		cancel()
		return nil, nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		os.RemoveAll(payloadDir)
		cancel()
		return nil, nil, err
	}
	if err := cmd.Start(); err != nil {
		os.RemoveAll(payloadDir)
		cancel()
		return nil, nil, err
	}

	var stdinMu sync.Mutex
	writeStdin := func(line []byte) {
		stdinMu.Lock()
		defer stdinMu.Unlock()
		_, _ = stdin.Write(append(line, '\n'))
	}
	closeStdin := func() {
		stdinMu.Lock()
		defer stdinMu.Unlock()
		_ = stdin.Close()
	}

	// 协议要求先 initialize，收到成功响应后才能发用户消息。
	initID := "init-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	initReq, _ := json.Marshal(map[string]any{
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
	})
	writeStdin(initReq)

	var initOnce sync.Once
	sendPrompt := func() {
		msg, _ := json.Marshal(map[string]any{
			"type":               "user",
			"parent_tool_use_id": nil,
			"message": map[string]any{
				"role":    "user",
				"content": contentBlocks(req.Prompt, req.Images),
			},
		})
		writeStdin(msg)
	}
	initFail := time.AfterFunc(25*time.Second, func() {
		initOnce.Do(func() {
			r.cfg.Logf("[code] initialize 超时，终止引擎")
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
		})
	})

	events := make(chan []byte, 64)
	errs := make(chan error, 1)

	var stderrBuf strings.Builder
	var mu sync.Mutex
	go func() {
		sc := bufio.NewScanner(stderr)
		sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
		for sc.Scan() {
			mu.Lock()
			if stderrBuf.Len() < 8<<10 {
				stderrBuf.WriteString(sc.Text())
				stderrBuf.WriteByte('\n')
			}
			mu.Unlock()
		}
	}()

	go func() {
		defer initFail.Stop()
		defer close(events)
		defer os.RemoveAll(payloadDir)
		defer cancel()
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 0, 256<<10), 8<<20)
		for sc.Scan() {
			line := append([]byte(nil), sc.Bytes()...)
			if reply, ok := r.answerControl(pickCtx, line); ok {
				writeStdin(reply)
				continue
			}
			if done, ok := handledInit(line, initID); ok {
				if done {
					initFail.Stop()
					initOnce.Do(sendPrompt)
					continue
				}
				continue
			}
			// 单轮任务拿到 result 就收尾：关掉输入流，引擎才会退出，
			// 否则 --print 会话会一直挂着等下一轮输入。
			if isResult(line) {
				closeStdin()
			}
			select {
			case events <- line:
			case <-timeoutCtx.Done():
				_ = cmd.Process.Kill()
				errs <- timeoutCtx.Err()
				return
			}
		}
		closeStdin()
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

	return events, errs, nil
}

// ListModels 用当前凭证问引擎要可用模型。
func (r *Runner) ListModels(ctx context.Context) ([]byte, error) {
	if r.cfg.SAT == nil || !r.cfg.SAT.LoggedIn() {
		return nil, fmt.Errorf("未登录：需先完成设备授权")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	token, err := r.cfg.SAT.SAT(ctx)
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "sophteam-code-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	payloadPath := filepath.Join(dir, "payload.json")
	payload, _ := json.Marshal(map[string]string{"type": "serviceAccount", "serviceAccountKey": token})
	if err := os.WriteFile(payloadPath, payload, 0o600); err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, r.cfg.EnginePath, "--list-models", "--config-dir", filepath.Join(dir, "config"))
	cmd.Env = engineEnv(payloadPath, os.Environ())
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("列出模型失败: %w; %s", err, truncate(string(out), 400))
	}
	return out, nil
}

// Status 供管理面展示。
func (r *Runner) Status() map[string]any {
	_, statErr := os.Stat(r.cfg.EnginePath)
	ok := statErr == nil
	loggedIn := r.cfg.SAT != nil && r.cfg.SAT.LoggedIn()
	return map[string]any{
		"engine":            r.cfg.EnginePath,
		"engine_ready":      ok,
		"logged_in":         loggedIn,
		"default_model":     r.cfg.DefaultModel,
		"default_workdir":   r.cfg.DefaultWorkDir,
		"permission_mode":   r.cfg.PermissionMode,
		"context_window":    r.cfg.ContextWindow,
		"max_output_tokens": r.cfg.MaxOutputTokens,
	}
}

// ContextWindow 返回配置的 --context-window 值（0 = 不传），
// 供上游 usage 估算换算 context_usage_ratio。
func (r *Runner) ContextWindow() int {
	if r == nil {
		return 0
	}
	return r.cfg.ContextWindow
}

// engineEnv 组装引擎环境变量：注入载荷文件，清掉可能泄漏的凭证变量。
//
// 强制注入 QODER_EXPOSE_TOKEN_USAGE=1：引擎默认把 usage 里的 token 计数清零
// （只留 context_usage_ratio 与 credits）；打开后 result.usage / modelUsage 才有
// 真实的 input_tokens / cache_read_input_tokens / output_tokens（实测 qodercli 1.1.71）。
// 多轮自动续写时引擎会把这些计数按轮累加（input/output 是各轮之和，context_usage_ratio 只反映末轮）。
func engineEnv(payloadPath string, base []string) []string {
	drop := map[string]bool{
		"QODER_SERVICE_ACCOUNT_KEY":     true,
		"QODERCN_SERVICE_ACCOUNT_KEY":   true,
		"QODER_PERSONAL_ACCESS_TOKEN":   true,
		"QODERCN_PERSONAL_ACCESS_TOKEN": true,
		"QODER_SDK_AUTH_PAYLOAD_FILE":   true,
		"QODER_EXPOSE_TOKEN_USAGE":      true,
	}
	out := make([]string, 0, len(base)+4)
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if drop[k] {
			continue
		}
		out = append(out, kv)
	}
	out = append(out,
		"QODER_SDK_AUTH_PAYLOAD_FILE="+payloadPath,
		"QODER_AGENT_SDK_ENTRYPOINT=sdk-ts",
		"QODER_AGENT_SDK_VERSION=1.1.5",
		"QODER_EXPOSE_TOKEN_USAGE=1",
	)
	return out
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// answerControl 处理引擎的控制请求：目前只需要回 fetch_service_account_token。
// 其余请求统一回错误，避免引擎一直等待。
func (r *Runner) answerControl(ctx context.Context, line []byte) ([]byte, bool) {
	var req struct {
		Type      string `json:"type"`
		RequestID string `json:"request_id"`
		Request   struct {
			Subtype string `json:"subtype"`
			Type    string `json:"type"`
		} `json:"request"`
	}
	if json.Unmarshal(line, &req) != nil || req.Type != "control_request" {
		return nil, false
	}
	sub := req.Request.Subtype
	if sub == "" {
		sub = req.Request.Type
	}
	r.cfg.Logf("[code] control_request subtype=%s", sub)
	if sub == "fetch_service_account_token" {
		tok, exp, err := r.cfg.SAT.SATExpiring(ctx)
		if err != nil {
			return controlError(req.RequestID, "service_account_token_unavailable", err.Error()), true
		}
		body := map[string]any{"token": tok}
		if exp > 0 {
			body["expires_at"] = exp
		}
		return controlSuccess(req.RequestID, body), true
	}
	return controlError(req.RequestID, "unsupported_control_request", "host 不支持 "+sub), true
}

func controlSuccess(id string, payload any) []byte {
	out, _ := json.Marshal(map[string]any{
		"type": "control_response",
		"response": map[string]any{
			"subtype":    "success",
			"request_id": id,
			"response":   payload,
		},
	})
	return out
}

func controlError(id, code, msg string) []byte {
	out, _ := json.Marshal(map[string]any{
		"type": "control_response",
		"response": map[string]any{
			"subtype":    "error",
			"request_id": id,
			"error":      msg,
			"code":       code,
		},
	})
	return out
}

// handledInit 识别 initialize 的响应：ok 表示这是控制响应（不透传给客户端），
// done 表示初始化成功、可以发用户消息。
func handledInit(line []byte, initID string) (done bool, ok bool) {
	var msg struct {
		Type     string `json:"type"`
		Response struct {
			Subtype   string `json:"subtype"`
			RequestID string `json:"request_id"`
			Error     string `json:"error"`
		} `json:"response"`
	}
	if json.Unmarshal(line, &msg) != nil || msg.Type != "control_response" {
		return false, false
	}
	if msg.Response.RequestID != initID {
		return false, true
	}
	return msg.Response.Subtype == "success", true
}

func isResult(line []byte) bool {
	var probe struct {
		Type string `json:"type"`
	}
	return json.Unmarshal(line, &probe) == nil && probe.Type == "result"
}

// Model 引擎上报的可用模型。
//
// 目录来自 initialize 握手的 available_models_update 事件，除名称与倍率外还带
// 窗口元数据（实测 engine 1.1.71：maxInputTokens 分 1M/200K/180K 三档；
// maxOutputTokens 恒 32000；availableContextWindows 为 --context-window 可接受档位；
// defaultContextWindow 恒 200000）。这些字段只用于面板展示，不参与推理决策。
type Model struct {
	Value       string  `json:"value"`
	DisplayName string  `json:"displayName"`
	PriceFactor float64 `json:"priceFactor"`
	Scene       string  `json:"scene,omitempty"`
	IsDefault   bool    `json:"isDefault,omitempty"`
	// OriginPriceFactor 原始倍率（有活动/折扣时与 PriceFactor 不同）。
	OriginPriceFactor float64 `json:"originPriceFactor,omitempty"`
	// MaxInputTokens 模型最大输入 token 数（0 = 引擎未上报）。
	MaxInputTokens int `json:"maxInputTokens,omitempty"`
	// MaxOutputTokens 模型单轮最大输出 token 数（引擎目录恒 32000）。
	MaxOutputTokens int `json:"maxOutputTokens,omitempty"`
	// AvailableContextWindows 引擎 --context-window 可接受的档位（如 [200000,400000,1000000]）。
	AvailableContextWindows []int `json:"availableContextWindows,omitempty"`
	// DefaultContextWindow 引擎目录的默认窗口标签（恒 200000）。
	DefaultContextWindow int `json:"defaultContextWindow,omitempty"`
}

// Catalog 只做 initialize 握手，取 available_models_update 后立即结束，
// 不发送用户消息，因此不产生模型调用与额度消耗。
func (r *Runner) Catalog(ctx context.Context) ([]Model, error) {
	if r.cfg.SAT == nil || !r.cfg.SAT.LoggedIn() {
		return nil, fmt.Errorf("未登录：需先完成设备授权")
	}
	// 超时给足 90s：取 SAT 走 Code 池轮询，池里若有一批 402 死号，首次选号会
	// 逐个试到可用账号（每个 ~0.3s，100 个约 30s），25s 会把握手截断在半路。
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	// 选号槽：同一次 Catalog 会话里的两次取 SAT（开头预检 + 引擎 fetch_service_account_token）
	// 必须 pin 在同一个账号上。否则第二次会按游标轮到下一个账号——在池里有大量 402 死号时
	// 会再扫半池死号（实测多花 ~16s）。
	ctx, _ = codepool.EnsurePickSlot(ctx)
	if _, _, err := r.cfg.SAT.SATExpiring(ctx); err != nil {
		return nil, err
	}

	dir, err := os.MkdirTemp("", "sophteam-catalog-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	payloadPath := filepath.Join(dir, "payload.json")
	if err := os.WriteFile(payloadPath, []byte(`{"type":"serviceAccount","serviceAccountTokenProvider":"host"}`), 0o600); err != nil {
		return nil, err
	}

	args := []string{
		"--print", "--output-format", "stream-json", "--input-format", "stream-json",
		"--cwd", firstNonEmpty(r.cfg.DefaultWorkDir, "/tmp"),
		"--config-dir", filepath.Join(dir, "config"),
		"--permission-mode", "dont_ask",
	}
	cmd := exec.CommandContext(ctx, r.cfg.EnginePath, args...)
	cmd.Dir = firstNonEmpty(r.cfg.DefaultWorkDir, "/tmp")
	cmd.Env = engineEnv(payloadPath, os.Environ())

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	_ = cmd.Start()
	defer func() {
		_ = stdin.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	}()

	var mu sync.Mutex
	write := func(b []byte) {
		mu.Lock()
		defer mu.Unlock()
		_, _ = stdin.Write(append(b, '\n'))
	}
	initID := "cat-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	initReq, _ := json.Marshal(map[string]any{
		"type":       "control_request",
		"request_id": initID,
		"request": map[string]any{
			"type":                           "initialize",
			"modelPolicyProvider":            false,
			"supportsCatalogReadyInitialize": true,
			"supportsAvailableModelsUpdate":  true,
			"supportsCommandsChanged":        false,
			"initializeTimeoutMs":            15000,
		},
	})
	write(initReq)

	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 256<<10), 8<<20)
	for sc.Scan() {
		line := append([]byte(nil), sc.Bytes()...)
		if reply, ok := r.answerControl(ctx, line); ok {
			write(reply)
			continue
		}
		var evt struct {
			Type    string  `json:"type"`
			Subtype string  `json:"subtype"`
			Models  []Model `json:"models"`
		}
		if json.Unmarshal(line, &evt) != nil {
			continue
		}
		if evt.Type == "system" && evt.Subtype == "available_models_update" && len(evt.Models) > 0 {
			return evt.Models, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("取模型目录超时: %w", err)
	}
	return nil, fmt.Errorf("引擎未上报模型目录")
}

// systemPromptArgs 构造系统提示相关参数。
//
// 引擎自带 Qoder 编码代理人设，问「你是谁」会答「我是 Qoder 编程助手」。
// ClearSystemPrompt 用空串覆盖它；SystemPrompt 非空则替换成自定义内容。
// 两者都未设置时不传参，保持引擎默认——默认行为不因这个开关改变。
func systemPromptArgs(req Request, cfg Config) []string {
	var out []string
	switch {
	case req.ClearSystemPrompt:
		out = []string{"--system-prompt", neutralSystemPrompt}
	case strings.TrimSpace(req.SystemPrompt) != "":
		out = []string{"--system-prompt", req.SystemPrompt}
	case cfg.ClearSystemPrompt:
		out = []string{"--system-prompt", neutralSystemPrompt}
	case strings.TrimSpace(cfg.SystemPrompt) != "":
		out = []string{"--system-prompt", cfg.SystemPrompt}
	}
	if req.DisableTools || cfg.DisableTools {
		// 禁用内置工具时显式告知模型工具边界。
		// 实测 MiniMax 在 plan 权限 + --tools "" 下仍会尝试调用 Write / ExitPlanMode，
		// 把 chat template 特殊 token 和工具调用载荷当正文吐出；声明后 A/B 泄漏率
		// 从 4/8 降到 0/8。
		//
		// 注意 --tools "" 只禁用引擎「内置」工具，调用方通过 MCP 声明的客户端工具
		// （req.MCPTools）仍然可用。此时绝不能说「没有任何可用工具 / 不要尝试调用
		// 任何工具」，否则模型会在「系统提示说无工具」与「工具列表里有声明」之间
		// 犹豫，随机放弃 tool_calls（实测 MiniMax-M4 用 get_weather 时 2/8 轮退化为
		// 纯文本拒答）。有客户端工具时改用「只有客户端声明的工具可用」的声明。
		notice := NoToolsSystemPrompt
		if len(req.MCPTools) > 0 {
			notice = ClientToolsSystemPrompt
		}
		// 有自定义 system prompt 时拼接进 --system-prompt（不依赖
		// --append-system-prompt 与 --system-prompt 的叠加语义）；没有时追加到引擎
		// 默认人设之后。
		if len(out) == 2 {
			out[1] = strings.TrimSpace(out[1]) + "\n\n" + notice
		} else {
			out = []string{"--append-system-prompt", notice}
		}
	}
	return out
}

// NoToolsSystemPrompt 在禁用内置工具（--tools ""）且没有客户端工具时追加到系统提示末尾。
const NoToolsSystemPrompt = "当前会话没有任何可用工具（没有文件读写、命令执行或计划文件等工具），不要尝试调用任何工具，不要写计划文件，也不要输出工具调用或特殊标记，直接用纯文本回答用户。"

// ClientToolsSystemPrompt 在禁用内置工具但存在客户端声明的工具（MCP）时追加到系统提示末尾。
// 只否定内置工具，同时明确客户端声明的工具可用且应按需调用。
const ClientToolsSystemPrompt = "当前会话没有内置工具（没有文件读写、命令执行或计划文件等工具），只可使用本次会话已声明的客户端工具；当用户问题需要这些工具时直接调用，不要写计划文件，也不要输出工具调用标签或特殊标记。"

// neutralSystemPrompt 是「清空人设」时实际下发的文本。
//
// 不能传空串：实测 `--system-prompt ""` 会被引擎当成「未提供」而回退到内置的
// Qoder 编码代理人设（问「你是谁」仍答「我是 Qoder 编程助手」）。传一句中性的
// 通用助手即可覆盖，同时不引入新的角色设定。
const neutralSystemPrompt = "You are a helpful assistant."

// ImageBlock 是发给引擎的多模态图片块，对应 SDK 的 ImageContentBlock。
type ImageBlock struct {
	Type   string      `json:"type"` // 固定 "image"
	Source ImageSource `json:"source"`
}

// ImageSource 图片来源：base64 内联或远程 URL。
type ImageSource struct {
	Type      string `json:"type"`                 // "base64" | "url"
	MediaType string `json:"media_type,omitempty"` // base64 时必填，如 image/png
	Data      string `json:"data,omitempty"`       // base64 时使用
	URL       string `json:"url,omitempty"`        // url 时使用
}

// contentBlocks 构造 user message 的 content 数组。
//
// 无图片时就是单条 text 块——与加入多模态之前的报文结构完全一致，
// 避免无图片的请求因类型变化触发引擎侧的解析差异。
func contentBlocks(prompt string, images []ImageBlock) []any {
	if len(images) == 0 {
		return []any{map[string]any{"type": "text", "text": prompt}}
	}
	blocks := make([]any, 0, len(images)+1)
	blocks = append(blocks, map[string]any{"type": "text", "text": prompt})
	for _, img := range images {
		blocks = append(blocks, img)
	}
	return blocks
}

// outputLimitAliases 是 --settings 里 model.preferences 的模型键名单：必须逐一写出
// 具体引擎别名（gmodel / mmodel_latest / …），引擎按解析后的模型键查偏好。
// 实测（qodercli 1.1.71）抽象路由别名 auto 不认该偏好，所以这里不依赖 auto。
var outputLimitAliases = []string{
	"auto",
	"ultimate", "fast", "efficient",
	"qmodel_latest", "qmodel_38max", "qmodel_38o", "qfmodel",
	"mmodel_latest", "jmodel",
	"kmodel_latest", "kmodel",
	"gmodel_latest", "gmodel", "gfmodel",
	"dmodel", "dfmodel",
	"mmodel", "xmodel",
	"smodel", "cmodel",
}

// outputLimitSettings 构造 --settings 的内联 JSON：
//
//	{"model":{"preferences":{"<alias>":{"maxTokens":N}, ...}}}
//
// 这是引擎 1.1.71 唯一生效的单轮输出上限入口（CLI --max-output-tokens 是死参数，
// 只注册了一个主循环不读的 generateContentConfig.maxOutputTokens）。
// 实测：设置 N 后上游请求 max_tokens=N；撞顶（stop_reason=max_tokens）时引擎自动
// 续写最多 2 次（num_turns≤3），3 轮仍未写完返回 is_error=true + 错误文案。
func outputLimitSettings(maxTokens int) string {
	prefs := make(map[string]map[string]int, len(outputLimitAliases))
	for _, a := range outputLimitAliases {
		prefs[a] = map[string]int{"maxTokens": maxTokens}
	}
	b, _ := json.Marshal(map[string]any{
		"model": map[string]any{"preferences": prefs},
	})
	return string(b)
}

// limitArgs 构造上下文窗口与最大输出 token 的引擎参数。
// 两者都为 0 时返回 nil（不传 flag，保持引擎默认）；任一非 0 时分别下发：
//   - --context-window <n>：引擎只接受模型目录 availableContextWindows 列出的档位，
//     不匹配时静默回退默认窗口（见 windows.go），不会报错；
//   - --settings <json>：经 model.preferences.<alias>.maxTokens 生效的输出上限
//     （实测 --max-output-tokens 在引擎 1.1.71 为 no-op，已不再下发）。
func limitArgs(cfg Config) []string {
	var out []string
	if cfg.ContextWindow > 0 {
		out = append(out, "--context-window", strconv.Itoa(cfg.ContextWindow))
	}
	if cfg.MaxOutputTokens > 0 {
		out = append(out, "--settings", outputLimitSettings(cfg.MaxOutputTokens))
	}
	return out
}

// thinkingArgs 把思考控制参数转成引擎参数。
//
// 三个参数都为空时返回 nil —— 不传任何相关 flag，引擎行为与改动前完全一致，
// 避免给未使用该能力的调用方引入行为变化。
func thinkingArgs(mode string, budget int, effort string) []string {
	var out []string
	if mode != "" {
		out = append(out, "--thinking", mode)
	}
	if budget > 0 {
		out = append(out, "--thinking-budget", strconv.Itoa(budget))
	}
	if effort != "" {
		out = append(out, "--reasoning-effort", effort)
	}
	return out
}
