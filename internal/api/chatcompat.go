package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/rsfree/sophteam2api/internal/modelredirect"

	"github.com/rsfree/sophteam2api/internal/code"
	"github.com/rsfree/sophteam2api/internal/reqlog"
)

// chatCompat 把 SophCode 引擎投影成 OpenAI Chat Completions。
//
// 前门：POST /code/v1/chat/completions（与号池的 /v1/* 并存，不抢路径）。
// 契约：公开错误体固定四键；不泄露上游 message / request id / URL / 异常字符串；
// 流式缺终态不伪造 stop。
//
// 引擎内置工具自行执行。客户端声明的工具由 MCP 协商并等待回填。

type chatMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	Name       string          `json:"name,omitempty"`
	// ToolCalls 只出现在 assistant 消息上。保留它是为了把「有调用、无结果」的
	// 未闭环历史写进投影文本，否则模型会重复调用同一个工具。
	ToolCalls []toolCall `json:"tool_calls,omitempty"`
}

type chatRequest struct {
	Model               string          `json:"model"`
	Messages            []chatMessage   `json:"messages"`
	Stream              bool            `json:"stream"`
	Tools               json.RawMessage `json:"tools,omitempty"`
	ToolChoice          json.RawMessage `json:"tool_choice,omitempty"`
	Functions           json.RawMessage `json:"functions,omitempty"`
	MaxTokens           *int            `json:"max_tokens,omitempty"`
	MaxCompletionTokens *int            `json:"max_completion_tokens,omitempty"`
	Temperature         *float64        `json:"temperature,omitempty"`
	TopP                *float64        `json:"top_p,omitempty"`
	Stop                json.RawMessage `json:"stop,omitempty"`
	N                   *int            `json:"n,omitempty"`
	// ReasoningEffort 是 OpenAI 标准的思考强度档位：
	// minimal / low / medium / high（另接受引擎原生的 max；none 等价于 disabled）。
	ReasoningEffort *string `json:"reasoning_effort,omitempty"`
	// Thinking 兼容两种写法：
	//   "enabled" / "disabled" / "auto" / "adaptive"
	//   {"type":"enabled","budget_tokens":2048}
	Thinking json.RawMessage `json:"thinking,omitempty"`
}

type publicError struct {
	Error publicErrorBody `json:"error"`
}

type publicErrorBody struct {
	Message string  `json:"message"`
	Type    string  `json:"type"`
	Param   *string `json:"param"`
	Code    string  `json:"code"`
}

// 固定文案表：绝不拼接上游文本。
const (
	msgInvalid           = "The request is invalid. Check the request parameters."
	msgUnsupported       = "This capability is not supported by the current model."
	msgNotFound          = "The requested model was not found."
	msgAuth              = "Invalid or missing API key."
	msgFilter            = "The request was rejected by the content policy."
	msgUnavailable       = "The service is temporarily unavailable."
	msgTimeout           = "The request timed out."
	msgUpstream          = "The upstream returned an invalid response."
	msgInternal          = "An internal error occurred."
	msgRateLimited       = "Too many requests. Retry later."
	msgPriceExceeded     = "The requested model exceeds the configured cost limit."
	msgWorkDirDenied     = "The requested working directory is not allowed."
	msgModeDenied        = "The requested permission mode is not allowed."
	toolResultTextPrefix = "（工具返回："
	toolResultTextSuffix = "）"
	// toolResultErrText 是引擎自执行工具失败时的固定文案。
	// 失败原文常含容器路径、命令、内部堆栈，属于上游实现细节，不下发。
	toolResultErrText = "（工具执行失败，错误详情已省略）"
)

// toolResultMaxRunes 是工具结果下发的统一上限。
// 流式与非流式对同一请求必须给出一致结果，不能因 stream 取值不同而裁剪不同长度。
// 4000 rune 约等于一屏代码加命令输出，单帧 4KB 对 SSE 无压力。
const toolResultMaxRunes = 4000

// ChatPolicy 是 /code/v1 投影的安全与成本边界。零值即可安全使用：
// 不开放工作目录头、强制 plan 只读投影、不限价、不限流。
//
// 为什么默认只读：这条前门是对公网暴露的普通推理口，调用方只需要「读问题、给答案」；
// 引擎本身带 Bash / Write / Edit，一旦允许写，持密钥者就能在容器里执行任意命令
// （实测可读到 /app/data/pool.json 里的上游密钥）。写能力只保留在管理面的 /code/run。
type ChatPolicy struct {
	// WorkRoot 非空时，X-Sophteam-Workdir 必须落在该目录内（符号链接解析后比较）。
	// 为空时一律拒绝该请求头，绝不回落到引擎默认目录。
	WorkRoot string
	// Permission 是投影固定使用的引擎权限模式；空 = plan（实测：禁写文件、无 Bash）。
	Permission string
	// MaxPrice > 0 时拒绝 priceFactor 超过该值的模型，防误选 8× 档位。
	MaxPrice float64
	// RPM > 0 时按自然分钟限流。
	RPM int

	mu     sync.Mutex
	window int64
	count  int
}

func (p *ChatPolicy) permission() string {
	if p.Permission == "" {
		return "plan"
	}
	return p.Permission
}

// allow 是进程级分钟窗口限流；RPM<=0 恒放行。
func (p *ChatPolicy) allow(now time.Time) bool {
	if p == nil || p.RPM <= 0 {
		return true
	}
	w := now.Unix() / 60
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.window != w {
		p.window, p.count = w, 0
	}
	if p.count >= p.RPM {
		return false
	}
	p.count++
	return true
}

// ResolveWorkDir 把请求头解析成引擎可用的绝对路径。
//
// 返回 ok=false 表示策略拒绝，调用方必须报错而不是回落到默认目录——
// 静默回落会让调用方以为自己指定的目录生效了。
func (p *ChatPolicy) ResolveWorkDir(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", true
	}
	if p.WorkRoot == "" {
		return "", false
	}
	root, err := filepath.Abs(p.WorkRoot)
	if err != nil {
		return "", false
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", false
	}
	// 两侧都解析符号链接：只做字面前缀比较会被 root/../data 或软链绕过。
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", false
	}
	abs, err := filepath.Abs(raw)
	if err != nil {
		return "", false
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", false
	}
	info, err := os.Stat(real)
	if err != nil || !info.IsDir() {
		return "", false
	}
	rel, err := filepath.Rel(realRoot, real)
	if err != nil {
		return "", false
	}
	if rel == "." {
		return real, true
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", false
	}
	return real, true
}

// engineMeta 是引擎给出的真实执行代价。
//
// Token 三键来自 result 的 modelUsage（engineEnv 强制注入 QODER_EXPOSE_TOKEN_USAGE=1
// 后引擎才上报）；若为 0（旧引擎 / 开关失效）则退回 context_usage_ratio × 生效窗口
// 与字符折算的估算。实测语义（qodercli 1.1.71）：
//   - InputTokens 含 CacheReadTokens（OpenAI prompt_tokens 口径）；
//   - 多轮自动续写时 InputTokens / OutputTokens / CacheReadTokens 是各轮之和，
//     Ratio 仅反映末轮上下文占比。
type engineMeta struct {
	Credits         float64
	NumTurns        int
	DurationMS      int64
	Ratio           float64
	InputTokens     int
	OutputTokens    int
	CacheReadTokens int
	// sawUsage 标记本轮的 assistant usage 事件已到达（工具路径等待收尾用，不对外）。
	sawUsage bool
	// 已补估或完成累计差分时，零值就是本轮的实际增量。
	accounted bool
	// truncated 标记本轮正文被 max_tokens / stop 截断（流式路径由 chatStream 回填），
	// 供多轮会话池判断引擎内部输出与客户端收到的内容是否一致。
	truncated bool
	// reply 是流式路径下实际下发给客户端的正文（供多轮会话校验历史回放）。
	reply string
}

func engineMetaMap(m engineMeta) map[string]any {
	return map[string]any{
		"credits":             m.Credits,
		"num_turns":           m.NumTurns,
		"duration_ms":         m.DurationMS,
		"context_usage_ratio": m.Ratio,
	}
}

// engineMetaMapIfAny 在没有任何真实数据时返回 nil：工具调用轮尚未产生 result，
// 下发一堆 0 会让客户端以为「零成本」而不是「本轮未结算」。
func engineMetaMapIfAny(m engineMeta) map[string]any {
	if m.Credits == 0 && m.NumTurns == 0 && m.DurationMS == 0 && m.Ratio == 0 {
		return nil
	}
	return engineMetaMap(m)
}

// safeToolResult 收敛工具输出：失败一律用固定文案，成功才截断下发。
func safeToolResult(content string, isError bool) string {
	if isError {
		return toolResultErrText
	}
	return truncate(content, toolResultMaxRunes)
}

func writePublicError(w http.ResponseWriter, status int, typ, code, message string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(publicError{Error: publicErrorBody{
		Message: message,
		Type:    typ,
		Param:   nil,
		Code:    code,
	}})
}

// RegisterChatCompat 挂载 OpenAI 兼容前门。
func RegisterChatCompat(mux *http.ServeMux, s *Server) {
	// OpenAI 兼容面同时挂在 /code/v1/* 与 /v1/*：
	//   - base_url 写 https://host/code 的客户端（含 jieapi 渠道 #434）会打 /code/v1/...；
	//   - base_url 写 https://host 的 OpenAI SDK / 网关默认拼 /v1/...，走同一组 handler
	//     （同一套鉴权、同一 Code 池、同一重定向与会话复用）。
	for _, base := range []string{"/code/v1", "/v1"} {
		mux.HandleFunc("POST "+base+"/chat/completions", s.chatCompletions)
		mux.HandleFunc("GET "+base+"/models", s.chatModels)
		mux.HandleFunc("GET "+base+"/policy", s.chatPolicyInfo)
	}
}

// chatPolicyInfo 把投影策略公开给客户端：页面据此决定是否显示工作目录输入框，
// 调用方也能在发请求前知道哪些模型会被成本上限挡住。策略本身不可被客户端修改。
func (s *Server) chatPolicyInfo(w http.ResponseWriter, r *http.Request) {
	if !s.authorizedCode(r) {
		writePublicError(w, http.StatusUnauthorized, "authentication_error", "invalid_api_key", msgAuth)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"workdir_root": s.Chat.WorkRoot,
		"permission":   s.Chat.permission(),
		"max_price":    s.Chat.MaxPrice,
		"rpm":          s.Chat.RPM,
	})
}

// 目录缓存放包级，避免给 Server 增加字段（该结构有其他会话在改）。
var (
	catalogMu    sync.Mutex
	catalogBySrv = map[*Server]*catalogEntry{}
)

type catalogEntry struct {
	models []code.Model
	at     time.Time
}

func (s *Server) codeCatalog(ctx context.Context) ([]code.Model, error) {
	catalogMu.Lock()
	defer catalogMu.Unlock()
	if e := catalogBySrv[s]; e != nil && time.Since(e.at) < 10*time.Minute {
		return e.models, nil
	}
	models, err := s.Code.Catalog(ctx)
	if err != nil {
		return nil, err
	}
	catalogBySrv[s] = &catalogEntry{models: models, at: time.Now()}
	return models, nil
}

func (s *Server) chatModels(w http.ResponseWriter, r *http.Request) {
	if !s.authorizedCode(r) {
		writePublicError(w, http.StatusUnauthorized, "authentication_error", "invalid_api_key", msgAuth)
		return
	}
	models, err := s.codeCatalog(r.Context())
	if err != nil {
		writePublicError(w, http.StatusServiceUnavailable, "server_error", "service_unavailable", msgUnavailable)
		return
	}
	now := time.Now().Unix()
	// 面板「模型重定向」：from 作为虚拟模型条目列出（客户端可发现），被 from 接管的
	// 目录条目只输出一次（以重定向名为准），避免同一 id 出现两条。
	var rules []modelredirect.Rule
	shadowed := map[string]bool{}
	if s.Redirects != nil {
		rules = s.Redirects.List()
		for _, rule := range rules {
			shadowed[rule.From] = true
		}
	}
	out := make([]map[string]any, 0, len(models)+len(rules))
	for _, m := range models {
		id := displayOrValue(m)
		if shadowed[id] {
			continue
		}
		// 严格 OpenAI /v1/models 字段：只留 id/object/created/owned_by。
		// 倍率、别名、场景等扩展信息全部隔离，不进入公开响应。
		out = append(out, map[string]any{
			"id":       id,
			"object":   "model",
			"created":  now,
			"owned_by": "sophteam",
		})
	}
	sort.SliceStable(rules, func(i, j int) bool {
		li, lj := strings.ToLower(rules[i].From), strings.ToLower(rules[j].From)
		if li != lj {
			return li < lj
		}
		return rules[i].From < rules[j].From
	})
	for _, rule := range rules {
		out = append(out, map[string]any{
			"id":       rule.From,
			"object":   "model",
			"created":  now,
			"owned_by": "sophteam",
		})
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": out})
}

// creditTap 扫描 result 事件里的 total_credits，供请求日志记账。
// 引擎只在最后一帧给总消耗，流式路径必须旁路观察。
type creditTap struct {
	mu      sync.Mutex
	credits float64
}

func (c *creditTap) set(v float64) {
	c.mu.Lock()
	c.credits = v
	c.mu.Unlock()
}

func (c *creditTap) get() float64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.credits
}

// wrap 透传事件，顺带识别 total_credits。
func (c *creditTap) wrap(in <-chan []byte) <-chan []byte {
	out := make(chan []byte)
	go func() {
		defer close(out)
		for line := range in {
			if bytes.Contains(line, []byte("total_credits")) {
				var probe struct {
					TotalCredits float64 `json:"total_credits"`
				}
				if json.Unmarshal(line, &probe) == nil && probe.TotalCredits > 0 {
					c.set(probe.TotalCredits)
				}
			}
			out <- line
		}
	}()
	return out
}

// errBodyCaptureLimit 是 statusWriter 捕获 HTTP 错误响应体的上限：只在错误分布
// 解析 error 信封（固定四键）时用，不落盘、不展示正文之外的内容。
const errBodyCaptureLimit = 8 << 10

// statusWriter 记录实际写出的状态码，供请求日志落账；同时透传 Flusher（流式路径依赖它）。
// 状态码 ≥400 时顺带捕获（≤8KB）响应体，供错误分布解析「客户端可见错误」。
type statusWriter struct {
	http.ResponseWriter
	status    int
	streamErr bool
	errBody   []byte
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if w.status >= http.StatusBadRequest && len(w.errBody) < errBodyCaptureLimit {
		n := min(len(b), errBodyCaptureLimit-len(w.errBody))
		w.errBody = append(w.errBody, b[:n]...)
	}
	n, err := w.ResponseWriter.Write(b)
	if err != nil {
		w.streamErr = true
	}
	return n, err
}

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap 让 http.ResponseController 能穿透到原始 ResponseWriter。
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (s *Server) chatCompletions(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	sw := &statusWriter{ResponseWriter: w}
	w = sw
	// 错误追踪槽：本请求最近一次失败尝试的上游原始形态（客户端可见错误附带这一列）。
	r, _ = withCodeErrTrace(r)
	rec := reqlog.Entry{At: start, Channel: reqlog.ChannelCode, Path: r.URL.Path}
	var ts *toolSession
	var turn *chatSessionTurn
	defer func() {
		// 未授权请求不算一次「调用」，与 /v1 口径一致不入账。
		if sw.status == 0 || sw.status == http.StatusUnauthorized {
			return
		}
		rec.Status = sw.status
		if rec.Stream && rec.Status == http.StatusOK && sw.streamErr {
			rec.Status, rec.Error = http.StatusBadGateway, "stream_interrupted"
		}
		rec.LatencyMS = time.Since(start).Milliseconds()
		// Code 池错误分布：客户端可见错误（HTTP 错误体，固定四键信封）。
		var errCode string
		if s.ErrStats != nil && rec.Status >= http.StatusBadRequest {
			errCode = s.recordClientHTTP(r, sw, rec.Model)
		}
		if rec.Status >= 400 && rec.Error == "" {
			rec.Error = fmt.Sprintf("http %d", rec.Status)
			if errCode != "" {
				rec.Error += " · " + errCode
			}
		}
		// 本轮请求实际绑定的 Code 池账号（会话选号槽）。
		if rec.AccountID == "" && turn != nil {
			if ref := chatTurnAccount(turn); ref.ID != "" {
				rec.AccountID, rec.AccountLabel = ref.ID, ref.Label
			}
		}
		if s.ReqLog != nil {
			s.ReqLog.Add(rec)
		}
	}()
	if !s.authorizedCode(r) {
		writePublicError(w, http.StatusUnauthorized, "authentication_error", "invalid_api_key", msgAuth)
		return
	}
	if s.Code == nil {
		writePublicError(w, http.StatusServiceUnavailable, "server_error", "service_unavailable", msgUnavailable)
		return
	}
	// 限流放在解析 body 之前：被挡的请求不该消耗解码与引擎启动成本。
	if !s.Chat.allow(time.Now()) {
		w.Header().Set("Retry-After", "60")
		writePublicError(w, http.StatusTooManyRequests, "rate_limit_error", "rate_limit_exceeded", msgRateLimited)
		return
	}

	var req chatRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20)).Decode(&req); err != nil {
		writePublicError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", msgInvalid)
		return
	}
	rec.Stream = req.Stream
	if req.N != nil && *req.N > 1 {
		writePublicError(w, http.StatusBadRequest, "invalid_request_error", "unsupported_parameter", msgUnsupported)
		return
	}
	if len(req.Messages) == 0 {
		writePublicError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", msgInvalid)
		return
	}
	prompt, backfill, err := prepareToolTurn(&req)
	if err != nil {
		writePublicError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", msgInvalid)
		return
	}
	owner := sha256.Sum256([]byte(callerToken(r)))
	if len(backfill) > 0 {
		ts = toolsPool.lockBatch(backfill, owner)
		if ts == nil {
			writePublicError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", msgInvalid)
			return
		}
		defer ts.mu.Unlock()
		setRecAccount(&rec, ts.sess)
	}

	workdir, ok := s.chatWorkDir(r, ts)
	if !ok {
		writePublicError(w, http.StatusBadRequest, "invalid_request_error", "workdir_denied", msgWorkDirDenied)
		return
	}
	// 回填只使用已启动进程的工具与思考参数。
	var runReq code.Request
	if ts == nil {
		tools, err := parseTools(firstNonEmptyRaw(req.Tools, req.Functions))
		think, thinkErr := parseThink(&req)
		if err != nil || thinkErr != nil {
			writePublicError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", msgInvalid)
			return
		}
		if toolChoiceNone(req.ToolChoice) {
			tools = nil
		}
		runReq = code.Request{
			Prompt:          prompt,
			WorkDir:         workdir,
			PermissionMode:  s.Chat.permission(),
			MCPTools:        tools,
			Thinking:        think.Mode,
			ThinkingBudget:  think.Budget,
			ReasoningEffort: think.Effort,
		}
	}

	displayModel := strings.TrimSpace(req.Model)
	if ts != nil {
		displayModel = ts.display
	} else if displayModel == "" {
		displayModel = s.Code.DefaultModel()
		if displayModel == "" {
			displayModel = "auto"
		}
	}
	// 面板「模型重定向」：客户端写的 from 先改写成引擎目录里的 to，再走目录匹配 / 计价 /
	// 引擎别名解析。回应里的 model 与请求日志都记改写后的目标名（与引擎实际调用的模型一致）。
	displayModel = s.redirectModel(displayModel)
	rec.Model = displayModel
	models, catalogErr := s.codeCatalog(r.Context())
	if catalogErr != nil && s.Chat.MaxPrice > 0 {
		writePublicError(w, http.StatusServiceUnavailable, "server_error", "service_unavailable", msgUnavailable)
		return
	}
	model := matchModel(models, displayModel)
	if ts != nil {
		model = ts.alias
		name := s.redirectModel(strings.TrimSpace(req.Model))
		if name != "" && !strings.EqualFold(name, displayModel) && !strings.EqualFold(matchModel(models, name), model) {
			writePublicError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", msgInvalid)
			return
		}
	}
	if catalogErr == nil {
		factor, found := chatModelFactor(models, model)
		if !found {
			writePublicError(w, http.StatusNotFound, "not_found_error", "not_found", msgNotFound)
			return
		}
		if s.Chat.MaxPrice > 0 && factor > s.Chat.MaxPrice {
			writePublicError(w, http.StatusForbidden, "invalid_request_error", "model_price_exceeded", msgPriceExceeded)
			return
		}
	}

	var ignored []string
	if req.Temperature != nil {
		ignored = append(ignored, "temperature")
	}
	if req.TopP != nil {
		ignored = append(ignored, "top_p")
	}
	if len(ignored) > 0 {
		log.Printf("[chat] model=%s ignored_params=%s", model, strings.Join(ignored, ","))
	}
	if ts != nil {
		s.resumeWithToolResults(w, r, req, ts, backfill, &rec)
		return
	}

	runReq.Model = model
	runReq.Images = resolveImageURLs(extractImages(req.Messages))
	// 模型不支持关闭思考时静默忽略 disabled，按模型默认行为执行（不报错）。
	if s.dropUnsupportedThinking(model, &runReq) {
		log.Printf("[chat] model=%s thinking=disabled unsupported; ignored", model)
	}
	if hasThinkingParams(runReq) {
		log.Printf("[chat] model=%s thinking=%s budget=%d effort=%s",
			model, runReq.Thinking, runReq.ThinkingBudget, runReq.ReasoningEffort)
	}
	if len(runReq.MCPTools) > 0 {
		// 挂起会话跨 HTTP 请求存活，由 Session 负责超时和关闭。
		base := runReq
		sess, err := s.Code.RunSession(context.Background(), runReq)
		if err != nil {
			s.chatMapEngineError(w, r, displayModel, err)
			return
		}
		ts = &toolSession{sess: sess, owner: owner, alias: model, display: displayModel, workdir: workdir, base: base}
		setRecAccount(&rec, sess)
		ts.mu.Lock()
		defer ts.mu.Unlock()
		s.driveToolSession(w, r, req, ts, &rec)
		return
	}
	// 所有非 MCP 请求（含 thinking / reasoning_effort 参数）都复用长驻引擎会话：
	// 同一段历史在引擎侧保持同一前缀，才能稳定命中上游 prompt cache（见
	// chat_session_cache.go）。思考参数并入会话签名；被上游拒绝时由
	// sessionThinkingFallback 透明去掉参数重试一次。
	chatPool := s.chatSessions()
	chatHashes := chatSessionHashes(owner, model, workdir, runReq, req.Messages)
	cs, events, errs, err := s.openChatSession(r.Context(), chatPool, owner, model, workdir, runReq, req.Messages, chatHashes)
	if err != nil {
		s.chatMapEngineError(w, r, displayModel, err)
		return
	}
	turn = &chatSessionTurn{cs: cs, hashes: chatHashes, req: runReq}
	if hasThinkingParams(runReq) {
		events, errs = s.sessionThinkingFallback(r.Context(), r, chatPool, owner, model, workdir, displayModel, req.Messages, turn, events, errs)
	}
	var csRawCredits float64
	var csReply string
	var csKeep bool
	defer func() {
		cur, hashes := turn.get()
		if cur != nil {
			s.finishChatSession(cur, csKeep, csRawCredits, csReply, chatPool, hashes, len(req.Messages))
		}
	}()

	if req.Stream {
		meta := s.chatStream(w, r, displayModel, model, parseOutputLimits(&req), events, errs)
		csRawCredits = meta.Credits
		csReply = meta.reply
		cur, _ := turn.get()
		if cur != nil {
			meta.Credits = cur.creditDelta(csRawCredits)
		}
		meta.record(&rec)
		csKeep = r.Context().Err() == nil && sw.status == http.StatusOK && !sw.streamErr && !meta.truncated && cur != nil && cur.sess.Alive()
		return
	}

	out, err := collectCompletion(events, errs)
	out.Engine = out.Engine.withEstimates(out.Content, s.usageWindow(model))
	cur, _ := turn.get()
	if cur != nil {
		csRawCredits = out.Engine.Credits
		out.Engine.Credits = cur.creditDelta(csRawCredits)
	}
	out.Engine.record(&rec)
	if out.Failure != nil {
		s.noteCodeAttempt(r, displayModel, engineEventToErrEvent(*out.Failure, displayModel))
	}
	if err != nil {
		s.chatMapEngineError(w, r, displayModel, err)
		return
	}
	if out.NoiseUnusable && len(out.ToolCalls) == 0 {
		log.Printf("[chat] model=%s minimax_noise_dropped", displayModel)
		s.chatMapEngineError(w, r, displayModel, errNoise)
		return
	}
	limits := parseOutputLimits(&req)
	content, truncated := limits.truncate(out.Content)
	message := map[string]any{"role": "assistant", "content": content}
	// 思考过程按 DeepSeek 的约定放进 reasoning_content；没有思考时不加这个键，
	// 避免客户端把它当成空字符串处理。
	if r := strings.TrimSpace(out.Reasoning); r != "" {
		message["reasoning_content"] = r
	}
	if len(out.ToolCalls) > 0 {
		message["tool_calls"] = out.ToolCalls
	}
	// 严格 OpenAI Chat Completions 字段：不注入 _alias / _engine /
	// _usage_estimated 这类扩展键（chat-adapter 规范要求隔离扩展字段）。
	usage := usageMap(out.Engine, content, s.usageWindow(model))
	if truncated {
		clampTruncatedUsage(usage, content)
	}
	resp := map[string]any{
		"id":      "chatcmpl-" + randToken(12),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   displayModel,
		"choices": []map[string]any{{
			"index":         0,
			"message":       message,
			"finish_reason": finishReason(truncated),
		}},
		// usage 必须基于截断后的内容：否则客户端看到 40 字符的输出却被告知用了 99 token。
		"usage": usage,
	}
	// 扣费与耗时只写日志：客户端响应头保持干净。
	if out.Engine.Credits > 0 || out.Engine.DurationMS > 0 {
		log.Printf("[chat] model=%s credits=%.6f duration_ms=%d turns=%d",
			displayModel, out.Engine.Credits, out.Engine.DurationMS, out.Engine.NumTurns)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if encErr := json.NewEncoder(w).Encode(resp); encErr == nil && cur != nil {
		csReply = content
		csKeep = !truncated && r.Context().Err() == nil
	}
}

type toolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type toolResult struct {
	ToolCallID string `json:"tool_call_id"`
	Content    string `json:"content"`
	IsError    bool   `json:"is_error,omitempty"`
}

type completionResult struct {
	Content     string
	Reasoning   string
	ToolCalls   []toolCall
	ToolResults []toolResult
	Engine      engineMeta
	// Failure 是错误终态的原始事实（error_code / errors[]），供错误分布记录。
	Failure *engineEventCompact
	// NoiseUnusable 表示整段正文是 MiniMax 工具调用泄漏、清洗后无可用内容。
	NoiseUnusable bool
}

// chatStream 逐块发送 SSE。引擎按整段 assistant 文本给内容，因此每个文本块一条 delta；
// 工具调用与结果分别是 tool_calls 与扩展的 tool_result，收到 result 才给 finish_reason。
// chatStream 推流。displayModel 是回显给客户端的名字（客户端自己写的），
// alias 是用于计算窗口的引擎别名。
// 返回值是 result 事件里的引擎元数据（credits / 真实 token），供调用方记请求日志。
func (s *Server) chatStream(w http.ResponseWriter, r *http.Request, displayModel, alias string, limits outputLimits, events <-chan []byte, errs <-chan error) (meta engineMeta) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writePublicError(w, http.StatusInternalServerError, "server_error", "internal_error", msgInternal)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	id := "chatcmpl-" + randToken(12)
	created := time.Now().Unix()

	send := func(v any) bool {
		b, _ := json.Marshal(v)
		if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	var content strings.Builder
	var sent, sentRunes, hold int
	var limited, complete, hadNoise bool
	window := s.usageWindow(alias)
	for _, stop := range limits.Stops {
		hold = max(hold, utf8.RuneCountInString(stop)-1)
	}
	defer func() {
		meta = meta.withEstimates(content.String(), window)
		meta.truncated = limited
		meta.reply = content.String()
		if sw, ok := w.(*statusWriter); ok && !complete {
			sw.streamErr = true
		}
	}()

	chunk := func(delta map[string]any, finish any) map[string]any {
		return map[string]any{
			"id": id, "object": "chat.completion.chunk", "created": created, "model": displayModel,
			"choices": []map[string]any{{"index": 0, "delta": delta, "finish_reason": finish}},
		}
	}

	// 只提交已能排除更早停止词的前缀。即使已匹配短词，前面也可能有跨块的长词。
	pushText := func(text string, final bool) bool {
		content.WriteString(text)
		if limited {
			return true
		}
		tail := content.String()[sent:]
		safe := utf8.RuneCountInString(tail)
		if !final {
			safe -= hold
		}
		if safe < 0 {
			return true
		}
		piece := tail[:limits.stopIndex(tail)]
		pieceRunes := utf8.RuneCountInString(piece)
		n := pieceRunes
		if limits.MaxRunes > 0 {
			n = min(n, limits.MaxRunes-sentRunes)
		}
		if n <= safe && (len(piece) < len(tail) || n < pieceRunes) {
			limited = true
		}
		n = min(n, safe)
		if n == 0 {
			return true
		}
		if n < pieceRunes {
			piece = string([]rune(piece)[:n])
		}
		if !send(chunk(map[string]any{"content": piece}, nil)) {
			return false
		}
		sent += len(piece)
		sentRunes += n
		return true
	}

	errorSent := false
	sendError := func(v any) bool {
		if errorSent {
			return true
		}
		errorSent = true
		if pe, ok := v.(publicError); ok {
			s.recordClientSSE(r, displayModel, pe)
		}
		return send(v)
	}
	sendUpstreamError := func() bool {
		return sendError(publicError{Error: publicErrorBody{
			Message: msgUpstream, Type: "api_error", Param: nil, Code: "stream_interrupted",
		}})
	}
	doneSent := false
	sendDone := func() bool {
		if doneSent {
			return true
		}
		doneSent = true
		// OpenAI 流式的约定：finish 之后补一个只带 usage 的 chunk。
		// 有引擎真值用真值（含缓存命中明细）；否则回退到 ratio × 窗口 与字符折算的估算。
		if !errorSent || content.Len() > 0 || meta.Ratio > 0 || meta.InputTokens > 0 || meta.OutputTokens > 0 {
			usage := usageMap(meta, content.String(), window)
			if limited {
				clampTruncatedUsage(usage, content.String()[:sent])
			}
			if !send(map[string]any{
				"id": id, "object": "chat.completion.chunk", "created": created,
				"model":   displayModel,
				"choices": []map[string]any{},
				"usage":   usage,
			}) {
				return false
			}
		}
		if _, err := fmt.Fprint(w, "data: [DONE]\n\n"); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	if !send(chunk(map[string]any{"role": "assistant"}, nil)) {
		return
	}

	toolIdx := 0
	finished := false
	seenToolCalls := map[string]bool{}
	for {
		select {
		case <-r.Context().Done():
			return
		case line, ok := <-events:
			if !ok {
				err := <-errs
				if !finished {
					s.noteStreamEnd(r, displayModel, err)
					if !pushText("", true) || !sendUpstreamError() {
						return
					}
				}
				complete = sendDone() && !errorSent && err == nil
				return
			}
			evs := parseEngine(line)
			if finished {
				// 终态之后只关心错误事实，其余一律丢弃。
				for _, ev := range evs {
					if ev.Kind == "error" && !sendUpstreamError() {
						return
					}
				}
				continue
			}
			for _, ev := range evs {
				switch ev.Kind {
				case "thinking":
					if !send(chunk(map[string]any{"reasoning_content": ev.Text}, nil)) {
						return
					}
				case "text":
					nr := sanitizeMiniMaxText(ev.Text)
					if nr.Noisy {
						hadNoise = true
					}
					if nr.Noisy && nr.Text == "" {
						continue
					}
					if !pushText(nr.Text, false) {
						return
					}
				case "tool_use":
					if seenToolCalls[ev.ToolID] {
						continue
					}
					seenToolCalls[ev.ToolID] = true
					delta := map[string]any{"tool_calls": []map[string]any{{
						"index": toolIdx,
						"id":    ev.ToolID,
						"type":  "function",
						"function": map[string]any{
							"name":      ev.Tool,
							"arguments": ev.Args,
						},
					}}}
					toolIdx++
					if !send(chunk(delta, nil)) {
						return
					}
				case "tool_result":
					if !seenToolCalls[ev.ToolID] {
						folded := foldedToolResultText(safeToolResult(ev.Result, ev.IsError))
						if !pushText(folded, false) {
							return
						}
						continue
					}
					if !send(chunk(map[string]any{"tool_result": map[string]any{
						"tool_call_id": ev.ToolID,
						"content":      safeToolResult(ev.Result, ev.IsError),
						"is_error":     ev.IsError,
					}}, nil)) {
						return
					}
				case "refused":
					meta = ev.meta()
					s.noteCodeAttempt(r, displayModel, engineEventToErrEvent(ev, displayModel))
					if !pushText("", true) || !sendError(publicError{Error: publicErrorBody{
						Message: msgFilter, Type: "invalid_request_error", Param: nil, Code: "content_filter",
					}}) {
						return
					}
					if !sendDone() {
						return
					}
					return
				case "error":
					finished = true
					meta = ev.meta()
					s.noteCodeAttempt(r, displayModel, engineEventToErrEvent(ev, displayModel))
					if !pushText("", true) || !sendUpstreamError() {
						return
					}
				case "result":
					finished = true
					meta = ev.meta()
					if !pushText("", true) {
						return
					}
					if hadNoise && sent == 0 && toolIdx == 0 {
						log.Printf("[chat] model=%s minimax_noise_dropped stream", displayModel)
						s.noteCodeAttempt(r, displayModel, noiseErrEvent(displayModel))
						if !sendUpstreamError() {
							return
						}
						continue
					}
					if !send(chunk(map[string]any{}, finishReason(limited))) {
						return
					}
				}
			}
		}
	}
}

// collectCompletion 非流式：聚合正文、工具调用与结果，等 result 取终态。
func collectCompletion(events <-chan []byte, errs <-chan error) (out completionResult, err error) {
	var b strings.Builder
	var reasoning strings.Builder
	defer func() {
		nr := sanitizeMiniMaxText(b.String())
		out.Content, out.NoiseUnusable = nr.Text, nr.Unusable
	}()
	finished := false
	seen := map[string]bool{}
	for line := range events {
		for _, ev := range parseEngine(line) {
			switch ev.Kind {
			case "thinking":
				reasoning.WriteString(ev.Text)
			case "text":
				b.WriteString(ev.Text)
			case "tool_use":
				if seen[ev.ToolID] {
					continue
				}
				seen[ev.ToolID] = true
				var tc toolCall
				tc.ID = ev.ToolID
				tc.Type = "function"
				tc.Function.Name = ev.Tool
				tc.Function.Arguments = ev.Args
				out.ToolCalls = append(out.ToolCalls, tc)
			case "tool_result":
				if !seen[ev.ToolID] {
					b.WriteString(foldedToolResultText(safeToolResult(ev.Result, ev.IsError)))
					continue
				}
				out.ToolResults = append(out.ToolResults, toolResult{
					ToolCallID: ev.ToolID,
					Content:    safeToolResult(ev.Result, ev.IsError),
					IsError:    ev.IsError,
				})
			case "refused":
				out.Engine = ev.meta()
				evc := ev
				out.Failure = &evc
				return out, errRefused
			case "error":
				out.Engine = ev.meta()
				evc := ev
				out.Failure = &evc
				return out, errEngine
			case "result":
				finished = true
				log.Printf("[code] result usage in=%d out=%d cache_read=%d ratio=%.6f credits=%.6f",
					ev.InputTokens, ev.OutputTokens, ev.CacheReadTokens, ev.Ratio, ev.Credits)
				out.Engine = ev.meta()
			}
		}
	}
	if err := <-errs; err != nil {
		return out, err
	}
	if !finished {
		return out, errInterrupted
	}
	out.Reasoning = reasoning.String()
	return out, nil
}

var (
	errRefused     = fmt.Errorf("content filter")
	errEngine      = fmt.Errorf("engine error")
	errInterrupted = fmt.Errorf("stream interrupted")
	errNoise       = fmt.Errorf("upstream tool-call noise")
)

func (s *Server) chatMapEngineError(w http.ResponseWriter, r *http.Request, model string, err error) {
	if s != nil {
		s.noteCodeFailure(r, model, err)
	}
	switch {
	case err == nil:
		writePublicError(w, http.StatusBadGateway, "api_error", "upstream_error", msgUpstream)
	case err == errRefused:
		writePublicError(w, http.StatusBadRequest, "invalid_request_error", "content_filter", msgFilter)
	case err == errInterrupted:
		writePublicError(w, http.StatusBadGateway, "api_error", "stream_interrupted", msgUpstream)
	case err == errNoise:
		// 整段正文是模型泄漏的禁用工具调用（MiniMax plan 模式），没有可下发内容。
		writePublicError(w, http.StatusBadGateway, "api_error", "invalid_upstream_response", msgUpstream)
	case strings.Contains(err.Error(), "未登录"):
		writePublicError(w, http.StatusServiceUnavailable, "server_error", "service_unavailable", msgUnavailable)
	case strings.Contains(err.Error(), "引擎不可用"), strings.Contains(err.Error(), "未配置引擎"):
		// 宿主没有引擎（例如 Linux 上没有 macOS 的 SophCode 二进制）。
		// 这是服务端能力缺失，不是上游异常——回 502 会把排查方向带偏。
		writePublicError(w, http.StatusServiceUnavailable, "server_error", "service_unavailable", msgUnavailable)
	case strings.Contains(err.Error(), "超时"), strings.Contains(err.Error(), "timeout"):
		writePublicError(w, http.StatusGatewayTimeout, "timeout_error", "upstream_timeout", msgTimeout)
	default:
		writePublicError(w, http.StatusBadGateway, "api_error", "invalid_upstream_response", msgUpstream)
	}
}

// chatWorkDir 解析客户端显式声明的 X-Sophteam-Workdir。
//
// 未带该头时返回空串（交给 Runner 用管理员配置的默认目录 / 会话原目录）：
// 默认目录来自服务端配置（SOPHTEAM_CODE_WORKDIR），客户端无法影响，因此不受
// WorkRoot 约束——生产容器默认目录是 /app，WorkRoot 配成 /tmp 时若把默认目录也
// 纳入校验会让所有未带头的请求 400。WorkRoot 只约束客户端可指定的目录。
// 带了头则必须唯一、非空、解析软链后在 WorkRoot 内，且回填时与会话原目录一致。
func (s *Server) chatWorkDir(r *http.Request, ts *toolSession) (string, bool) {
	values := r.Header.Values("X-Sophteam-Workdir")
	if len(values) == 0 {
		return "", true
	}
	if len(values) != 1 || strings.TrimSpace(values[0]) == "" {
		return "", false
	}
	if s.Chat.WorkRoot == "" {
		return "", false
	}
	dir, ok := s.Chat.ResolveWorkDir(values[0])
	if !ok {
		return "", false
	}
	if ts != nil && ts.workdir != dir {
		return "", false
	}
	return dir, true
}

// 别名解析和倍率校验必须使用同一份目录快照。
func chatModelFactor(models []code.Model, model string) (float64, bool) {
	for _, m := range models {
		if m.Value == model {
			return m.PriceFactor, true
		}
	}
	return 0, false
}

// flattenMessages 把对话压成引擎可读的文本记录。
// tool 结果按契约折叠成文本，不伪造 tool_calls；system 作为前置指令。
func flattenMessages(msgs []chatMessage) (string, error) {
	closed, _ := pairToolHistory(msgs)
	var b strings.Builder
	for _, m := range msgs {
		text := contentText(m.Content)
		switch m.Role {
		case "system", "developer":
			b.WriteString("系统指令：")
			b.WriteString(text)
			b.WriteString("\n\n")
		case "user":
			b.WriteString("用户：")
			b.WriteString(text)
			b.WriteString("\n\n")
		case "assistant":
			b.WriteString("助手：")
			b.WriteString(text)
			for i, tc := range m.ToolCalls {
				b.WriteString("\n（曾调用：")
				b.WriteString(tc.Function.Name)
				b.WriteString("(")
				b.WriteString(tc.Function.Arguments)
				b.WriteString(")")
				if !closed[&m.ToolCalls[i]] {
					b.WriteString("，结果未回传")
				}
				b.WriteString("）")
			}
			b.WriteString("\n\n")
		case "tool", "function":
			b.WriteString("（工具返回：")
			b.WriteString(text)
			b.WriteString("）\n\n")
		default:
			return "", fmt.Errorf("unsupported role")
		}
	}
	b.WriteString("请回复最后一条用户消息。")
	return b.String(), nil
}

func contentText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) == nil {
		var b strings.Builder
		for _, p := range parts {
			if p.Type == "text" {
				b.WriteString(p.Text)
			}
		}
		return b.String()
	}
	return ""
}

func foldedToolResultText(result string) string {
	return toolResultTextPrefix + result + toolResultTextSuffix
}

func randToken(n int) string {
	buf := make([]byte, n)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}

func truncate(s string, n int) string {
	if len([]rune(s)) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}

// displayOrValue 返回对外暴露的模型主键：优先真实模型名，缺失时退回引擎别名。
func displayOrValue(m code.Model) string {
	if n := strings.TrimSpace(m.DisplayName); n != "" {
		return n
	}
	return m.Value
}

// matchModel 在模型目录里做大小写不敏感的匹配，返回引擎别名。
// 未命中时原样返回，交给引擎报 404——不在这里编造兜底，否则错名字会被
// 静默路由到别的模型。
func matchModel(models []code.Model, name string) string {
	lower := strings.ToLower(strings.TrimSpace(name))
	if lower == "" {
		return name
	}
	for _, m := range models {
		if strings.ToLower(strings.TrimSpace(m.DisplayName)) == lower ||
			strings.ToLower(strings.TrimSpace(m.Value)) == lower {
			return m.Value
		}
	}
	return name
}

// estimateTokens 估算 token 用量。
//
// 引擎不回报 token（result 事件的 usage 全为 0），但给了 context_usage_ratio：
// 实测该比例 = 输入 token / 生效上下文窗口，其中约 1110 token 是固定的系统开销
// （agent 人设 + 工具定义）。window 由调用方按模型与 --context-window 配置给出
// （见 Server.usageWindow / code.EffectiveContextWindow）。
//
// completion 按字符折算：CJK 与全角符号 2 字符/token，其余 4 字符/token。
// 这是估算，误差可达 ±30%（代码、数字的 token 密度与自然语言不同），
// 扣费只能看服务端日志（credits=...），响应头与 body 均不暴露。
func estimateTokens(ratio float64, completion string, window float64) (prompt, comp, total int) {
	if ratio > 0 && window > 0 {
		prompt = int(math.Round(ratio * window))
	}
	comp = estimateCompletion(completion)
	total = prompt + comp
	return
}

// estimateCompletion 按字符折算完成 token：CJK 与全角符号 2 字符/token，其余 4 字符/token。
func estimateCompletion(completion string) int {
	var cjk, other int
	for _, r := range completion {
		if r >= 0x2E80 {
			cjk++
		} else {
			other++
		}
	}
	comp := cjk/2 + other/4
	if comp == 0 && completion != "" {
		comp = 1
	}
	return comp
}

// clampTruncatedUsage 在网关按请求的 max_tokens / stop 截断正文后，把 usage 的
// completion_tokens 夹到「截断后正文」的字符估算值（min(真实值, 截断估算)），
// total_tokens 同步重算。引擎实际生成并计费了全量输出（credits 仍记全量），
// 但客户端只收到截断后的内容，沿用既有约定：usage 必须基于截断后的内容。
func clampTruncatedUsage(u map[string]any, content string) {
	ct, ok := u["completion_tokens"].(int)
	if !ok || ct <= 0 {
		return
	}
	est := estimateCompletion(content)
	if est >= ct {
		return
	}
	u["completion_tokens"] = est
	if pt, ok := u["prompt_tokens"].(int); ok {
		u["total_tokens"] = pt + est
	}
}

// usageMap 构造 OpenAI 风格的 usage 对象。
//
// 引擎上报了真实 token 时优先使用真值：
//   - prompt_tokens = InputTokens（已含缓存命中的部分，OpenAI 口径）
//   - prompt_tokens_details.cached_tokens = CacheReadTokens（有缓存命中时才带）
//   - completion_tokens = OutputTokens（多轮续写时为各轮之和）
//
// 否则回退到按 context_usage_ratio 与生效窗口（window）的估算。
func usageMap(meta engineMeta, completion string, window float64) map[string]any {
	meta = meta.withEstimates(completion, window)
	u := map[string]any{
		"prompt_tokens":     meta.InputTokens,
		"completion_tokens": meta.OutputTokens,
		"total_tokens":      meta.InputTokens + meta.OutputTokens,
	}
	if cached := min(meta.InputTokens, meta.CacheReadTokens); cached > 0 {
		u["prompt_tokens_details"] = map[string]any{"cached_tokens": cached}
	}
	return u
}

func (m engineMeta) withEstimates(completion string, window float64) engineMeta {
	if m.accounted {
		return m
	}
	if m.InputTokens <= 0 {
		p, _, _ := estimateTokens(m.Ratio, "", window)
		m.InputTokens = max(p, m.CacheReadTokens)
	}
	if m.OutputTokens <= 0 {
		m.OutputTokens = estimateCompletion(completion)
	}
	m.accounted = true
	return m
}

func (m engineMeta) record(rec *reqlog.Entry) {
	rec.Credits = m.Credits
	rec.PromptTokens = m.InputTokens
	rec.OutputTokens = m.OutputTokens
	rec.CachedTokens = min(m.InputTokens, m.CacheReadTokens)
}

// maxInlineImage 单张内联图片的 base64 上限。引擎走 stdin 接收，过大的块会
// 让整条协议报文难以解析；5 MiB 已覆盖常规截图。
const maxInlineImage = 5 << 20

// extractImages 提取随消息下发的图片，转成引擎的 ImageContentBlock。
//
// 只取最后一条 user 消息：更早的历史图片已由 flattenMessages 压平成文本，
// 重复上传既费额度也没有语义价值。
//
// 两种来源都支持：
//   - data:image/<type>;base64,<payload>  → base64 块
//   - http(s)://...                       → url 块（网关校验并下载）
func extractImages(msgs []chatMessage) []code.ImageBlock {
	var last *chatMessage
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" {
			last = &msgs[i]
			break
		}
	}
	if last == nil || len(last.Content) == 0 {
		return nil
	}
	var parts []struct {
		Type     string `json:"type"`
		ImageURL struct {
			URL string `json:"url"`
		} `json:"image_url"`
	}
	if json.Unmarshal(last.Content, &parts) != nil {
		return nil // content 是纯字符串时没有图片
	}
	var out []code.ImageBlock
	for _, p := range parts {
		if p.Type != "image_url" || p.ImageURL.URL == "" {
			continue
		}
		u := p.ImageURL.URL
		if rest, ok := strings.CutPrefix(u, "data:"); ok {
			media, data, ok := strings.Cut(rest, ";base64,")
			if !ok || data == "" || len(data) > maxInlineImage || !strings.HasPrefix(media, "image/") {
				continue
			}
			out = append(out, code.ImageBlock{
				Type:   "image",
				Source: code.ImageSource{Type: "base64", MediaType: media, Data: data},
			})
			continue
		}
		if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
			continue
		}
		// 私有网段拒绝：否则调用方可让引擎去请求云元数据或内网服务。
		if privateURL(u) {
			continue
		}
		out = append(out, code.ImageBlock{
			Type:   "image",
			Source: code.ImageSource{Type: "url", URL: u},
		})
	}
	return out
}

// privateURL 预检 URL 和字面地址。域名在实际拨号前解析并固定到已验证的 IP。
func privateURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil {
		return true
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".internal") || strings.HasSuffix(host, ".local") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && !publicImageIP(ip)
}

var blockedImageRanges = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"), // 包含云元数据服务地址
	netip.MustParsePrefix("168.63.129.16/32"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("2001::/32"),
}

func publicImageIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if ip.Zone() != "" || !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return false
	}
	// 只允许全球单播 IPv6 段，排除本地转换前缀。
	if ip.Is6() && ip.As16()[0]&0xe0 != 0x20 {
		return false
	}
	for _, network := range blockedImageRanges {
		if network.Contains(ip) {
			return false
		}
	}
	return true
}

func newImageHTTPClient(
	lookup func(context.Context, string, string) ([]netip.Addr, error),
	dial func(context.Context, string, string) (net.Conn, error),
) *http.Client {
	denied := fmt.Errorf("图片地址不可用")
	// 禁用环境代理和连接复用，每个跳转都重新校验实际目标，TLS 仍使用原域名。
	transport := &http.Transport{DisableKeepAlives: true}
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, denied
		}
		ips, err := lookup(ctx, "ip", host)
		if err != nil || len(ips) == 0 {
			return nil, denied
		}
		for _, ip := range ips {
			if !publicImageIP(ip) {
				return nil, denied
			}
		}
		for _, ip := range ips {
			conn, err := dial(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
			if err == nil {
				return conn, nil
			}
		}
		return nil, denied
	}
	return &http.Client{
		Transport: transport, Timeout: 30 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 || privateURL(req.URL.String()) {
				return denied
			}
			return nil
		},
	}
}

var imageHTTPClient = newImageHTTPClient(net.DefaultResolver.LookupNetIP, (&net.Dialer{}).DialContext)

// resolveImageURLs 把 url 型图片块就地下载成 base64。
//
// 引擎收到 UrlImageSource 并不会自己去拉（实测回「无法加载」），所以统一由
// 本服务取回再内联下发。下载失败的图片直接丢弃——宁可少识别一张，也不让
// 整个请求因为一张挂掉的外链失败。
func resolveImageURLs(imgs []code.ImageBlock) []code.ImageBlock {
	return resolveImagesWithClient(imgs, imageHTTPClient)
}

func resolveImagesWithClient(imgs []code.ImageBlock, client *http.Client) []code.ImageBlock {
	if len(imgs) == 0 {
		return imgs
	}
	// 按下标写入以保证顺序与请求一致；失败的留空，最后统一过滤。
	out := make([]code.ImageBlock, len(imgs))
	var wg sync.WaitGroup
	// 并发上限 4：多图请求不该把出口带宽和上游压满，但要并行到能摊薄
	// 单张 30 秒的下载耗时。
	limit := make(chan struct{}, 4)
	for i, img := range imgs {
		if img.Source.Type != "url" {
			out[i] = img
			continue
		}
		wg.Add(1)
		go func(i int, url string) {
			defer wg.Done()
			limit <- struct{}{}
			defer func() { <-limit }()
			if b, ok := fetchImage(client, url); ok {
				out[i] = b
			}
		}(i, img.Source.URL)
	}
	wg.Wait()

	res := make([]code.ImageBlock, 0, len(out))
	for _, b := range out {
		if b.Type != "" {
			res = append(res, b)
		}
	}
	return res
}

// fetchImage 下载远程图片并转成 base64 块。
//
// 只接受 Content-Type 为 image/* 的响应，且限制在 maxInlineImage 以内：
// 不校验类型的话，调用方可以让服务把任意二进制（甚至内网服务的响应体）
// 当作图片塞进上下文。
func fetchImage(client *http.Client, raw string) (code.ImageBlock, bool) {
	if privateURL(raw) {
		return code.ImageBlock{}, false
	}
	req, err := http.NewRequest(http.MethodGet, raw, nil)
	if err != nil {
		return code.ImageBlock{}, false
	}
	resp, err := client.Do(req)
	if err != nil {
		return code.ImageBlock{}, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return code.ImageBlock{}, false
	}
	ct := resp.Header.Get("Content-Type")
	if !strings.HasPrefix(ct, "image/") {
		return code.ImageBlock{}, false
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxInlineImage+1))
	if err != nil || len(data) == 0 || len(data) > maxInlineImage {
		return code.ImageBlock{}, false
	}
	if i := strings.IndexByte(ct, ';'); i >= 0 { // 去掉 charset 等参数
		ct = strings.TrimSpace(ct[:i])
	}
	return code.ImageBlock{
		Type: "image",
		Source: code.ImageSource{
			Type:      "base64",
			MediaType: ct,
			Data:      base64.StdEncoding.EncodeToString(data),
		},
	}, true
}

// outputLimits 是客户端要求的输出约束。
//
// 引擎不支持请求级的生成控制（SDK 里的 maxOutputTokens 只是模型能力声明），
// 所以这里只能事后裁剪：钱照花，但客户端拿到的长度与停止词符合预期。
type outputLimits struct {
	MaxRunes int // 0 表示不限
	Stops    []string
}

// parseOutputLimits 解析 max_tokens / max_completion_tokens / stop。
// token 与字符的换算取 CJK 常见密度 2 字符/token。
func parseOutputLimits(req *chatRequest) outputLimits {
	var l outputLimits
	if req.MaxTokens != nil && *req.MaxTokens > 0 {
		l.MaxRunes = min(*req.MaxTokens, math.MaxInt/2) * 2
	} else if req.MaxCompletionTokens != nil && *req.MaxCompletionTokens > 0 {
		l.MaxRunes = min(*req.MaxCompletionTokens, math.MaxInt/2) * 2
	}
	if len(req.Stop) > 0 {
		var one string
		if json.Unmarshal(req.Stop, &one) == nil {
			if one != "" {
				l.Stops = []string{one}
			}
		} else {
			var many []string
			if json.Unmarshal(req.Stop, &many) == nil {
				for _, x := range many {
					if x != "" {
						l.Stops = append(l.Stops, x)
					}
				}
			}
		}
	}
	return l
}

// truncate 按停止词与长度上限裁剪，返回是否发生了截断。
func (l outputLimits) truncate(content string) (string, bool) {
	end := l.stopIndex(content)
	cut := end < len(content)
	content = content[:end]
	if l.MaxRunes > 0 {
		if r := []rune(content); len(r) > l.MaxRunes {
			content = string(r[:l.MaxRunes])
			cut = true
		}
	}
	return content, cut
}

// finishReason 给出终止原因：被客户端限制截断时用标准值 length。
func finishReason(truncated bool) string {
	if truncated {
		return "length"
	}
	return "stop"
}

func (l outputLimits) stopIndex(content string) int {
	end := len(content)
	for _, stop := range l.Stops {
		if stop != "" {
			if i := strings.Index(content, stop); i >= 0 && i < end {
				end = i
			}
		}
	}
	return end
}

func (l outputLimits) hitStop(content string) bool {
	return l.stopIndex(content) < len(content)
}

// thinkSpec 是解析后的思考控制参数，直接映射到引擎的三个 flag。
type thinkSpec struct {
	Mode   string // auto / adaptive / enabled / disabled
	Budget int    // >0 时引擎隐含 enabled
	Effort string // low / medium / high / max
}

// maxThinkBudget 是思考预算的防护上限。引擎未声明上限，这里取 128K ——
// 超过常规上下文窗口一半的预算没有实际意义，但会显著拉高延迟与费用。
const maxThinkBudget = 128000

var (
	validThinkModes = map[string]bool{"auto": true, "adaptive": true, "enabled": true, "disabled": true}
	// 引擎 EffortLevel 是 low/medium/high/max。OpenAI 的 minimal 语义是
	// 「几乎不思考」，映射到引擎最低档 low —— 引擎没有更低的档位。
	effortAlias = map[string]string{"minimal": "low"}
	validEffort = map[string]bool{"low": true, "medium": true, "high": true, "max": true}
)

// parseThink 解析 reasoning_effort 与 thinking。
//
// 两者都缺省时返回零值，调用方据此不传任何 flag（保持旧行为）。
func parseThink(req *chatRequest) (thinkSpec, error) {
	var sp thinkSpec

	if req.ReasoningEffort != nil {
		v := strings.ToLower(strings.TrimSpace(*req.ReasoningEffort))
		if v != "" {
			if v == "none" {
				// OpenAI 语义：none = 不思考。等价于 thinking=disabled；
				// 不支持关闭思考的模型会被静默忽略（见 thinking.go）。
				sp.Mode = "disabled"
			} else {
				if alias, ok := effortAlias[v]; ok {
					v = alias
				}
				if !validEffort[v] {
					return sp, fmt.Errorf("invalid reasoning_effort %q", v)
				}
				sp.Effort = v
			}
		}
	}

	if len(req.Thinking) > 0 {
		// 字符串形式
		var mode string
		if json.Unmarshal(req.Thinking, &mode) == nil {
			mode = strings.ToLower(strings.TrimSpace(mode))
			if mode != "" {
				if !validThinkModes[mode] {
					return sp, fmt.Errorf("invalid thinking %q", mode)
				}
				sp.Mode = mode
			}
		} else {
			var obj struct {
				Type         string `json:"type"`
				BudgetTokens int    `json:"budget_tokens"`
				Budget       int    `json:"budget"`
			}
			if err := json.Unmarshal(req.Thinking, &obj); err != nil {
				return sp, fmt.Errorf("invalid thinking object")
			}
			if t := strings.ToLower(strings.TrimSpace(obj.Type)); t != "" {
				if !validThinkModes[t] {
					return sp, fmt.Errorf("invalid thinking.type %q", t)
				}
				sp.Mode = t
			}
			b := obj.BudgetTokens
			if b == 0 {
				b = obj.Budget
			}
			if b < 0 || (sp.Mode != "disabled" && b > maxThinkBudget) {
				return sp, fmt.Errorf("thinking budget %d out of range", b)
			}
			sp.Budget = b
		}
	}

	// thinking=disabled 与 reasoning_effort 相互矛盾（一个要求不思考、
	// 一个要求高强度思考）。以更明确的 disabled 为准，避免把矛盾参数
	// 直接丢给引擎导致行为不可预测。
	if sp.Mode == "disabled" {
		sp.Budget = 0
		sp.Effort = ""
	}

	// 引擎的 enabled 模式在缺 budget 时会返回 502：实测 "enabled" 与
	// {"type":"enabled"} 都是 HTTP 502，加上 budget_tokens 则正常。
	// 无预算的 enabled 语义正是「开启思考、深度自适应」，与 adaptive 等价，
	// 因此降级为 adaptive，而不是把这个上游缺陷透成 502。
	if sp.Mode == "enabled" && sp.Budget == 0 {
		sp.Mode = "adaptive"
	}
	return sp, nil
}
