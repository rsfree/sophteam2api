// Package api 提供号池管理面（JSON API + 内置面板）。
package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rsfree/sophteam2api/internal/clientkeys"
	"github.com/rsfree/sophteam2api/internal/code"
	"github.com/rsfree/sophteam2api/internal/codepool"
	"github.com/rsfree/sophteam2api/internal/modelredirect"
	"github.com/rsfree/sophteam2api/internal/onboard"
	"github.com/rsfree/sophteam2api/internal/platform"
	"github.com/rsfree/sophteam2api/internal/pool"
	"github.com/rsfree/sophteam2api/internal/reqlog"
	"github.com/rsfree/sophteam2api/internal/sat"
	"github.com/rsfree/sophteam2api/internal/sessions"
	"github.com/rsfree/sophteam2api/internal/sms"
	"github.com/rsfree/sophteam2api/internal/upstream"
	"github.com/rsfree/sophteam2api/internal/welfare"
)

// Server 管理面。
type Server struct {
	Pool      *pool.Pool
	AdminKey  string
	LocalKey  string
	Upstream  string
	Client    *http.Client
	StartedAt time.Time
	Welfare   *welfare.Service
	// Platform 平台侧只读客户端（余额 / 用量），会话凭证复用 Welfare
	Platform *platform.Client
	// Sessions 额外导入的 Web 会话池（探活 / 刷新 / 增长域）
	Sessions *sessions.Store
	// TeamClient 团队域客户端（sophteam.sophnet.com）
	TeamClient *sessions.Client
	// SAT 设备授权 + 运行时租约（推理凭证由租约按需签发）
	SAT *sat.Service
	// Code 编码代理（官方 SophCode 引擎）
	Code *code.Runner
	// Onboard 一键接入（手机号/会话 → 组织 → 项目 → 明文密钥）
	Onboard *onboard.Client
	// Chat 是 /code/v1 投影策略（工作目录根、只读权限模式、成本上限、限流）。
	Chat ChatPolicy
	// ChatSessionTTL / ChatSessionMax：/code/v1 多轮会话池参数（0 时用默认 10m / 32）。
	ChatSessionTTL time.Duration
	ChatSessionMax int
	chatSessMu     sync.Mutex
	chatSessPool   *chatSessionPool
	// Keys 面板新建的下游调用密钥；nil = 未启用。
	Keys *clientkeys.Store
	// Redirects 面板维护的 /v1 模型重定向规则；nil = 未启用。
	Redirects *modelredirect.Store
	// Aliases 环境变量旧别名（只读，面板展示 + 冲突提示用）。
	Aliases map[string]string
	// Allowlist 与 /v1 共用的模型白名单（下拉过滤 + 重定向目标校验）。
	Allowlist map[string]bool
	// SMS 接码平台客户端（豪猪）；nil 或未配置时 sms 接口返回 503。
	SMS *sms.Client
	// CodePool 多账号 Code 池（/code 与 /code/v1 的 SAT 来源）。
	CodePool *codepool.Pool
	// InviteToken / SophteamBase：一键接入后自动兑换 Sophteam 联系人邀请（可选）。
	InviteToken  string
	SophteamBase string
	// LoginFile：注册后设置的登录账号/密码落盘文件（0600）；空 = 不落盘。
	LoginFile string
	// CodeAllowLocalKey 允许 /code* 同时接受 LOCAL_KEY（默认 false：只认 ADMIN_KEY）。
	// 引擎自带 Bash/Write，放开等于把「调模型」升级成「能在容器里执行命令」。
	CodeAllowLocalKey bool
	// ReqLog 请求级明细（排障用）；nil = 未启用
	ReqLog *reqlog.Log
	// thinkingRejectMu / thinkingRejects：动态学习到的「不支持关闭思考」模型别名
	// （首字母小写，仅限包内；静态表见 thinking.go）。
	thinkingRejectMu sync.Mutex
	thinkingRejects  map[string]bool
}

// 面板路径。与 workbuddy2api 对齐：页面在 /panel/，接口在 /panel/api/*。
//
// adminAlias 是旧路径别名，只为兼容既有脚本与隧道里的习惯用法保留；
// 公网入口层对 /admin 一律 404（见 deploy/ai-prod/nginx），别名不会暴露出去。
const (
	PanelPage  = "/panel/"
	PanelAPI   = "/panel/api"
	adminAlias = "/admin"
)

// Register 挂载全部管理路由。
func (s *Server) Register(mux *http.ServeMux) {
	s.registerPanelStatic(mux)
	mux.HandleFunc("GET /code", s.codePanel)
	mux.HandleFunc("GET /code/{$}", s.codePanel)
	// 未命中的接口给 JSON 404，别掉进页面处理器返回 HTML（前端 fetch 会解析失败）
	mux.HandleFunc("GET "+PanelAPI+"/", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
	})
	for _, p := range []string{PanelAPI, adminAlias} {
		s.registerCore(mux, p)
		s.registerWelfare(mux, p)
		s.registerSessions(mux, p)
		s.registerSAT(mux, p)
		s.registerCode(mux, p)
		s.registerOnboard(mux, p)
		s.registerKeys(mux, p)
		s.registerRedirects(mux, p)
		s.registerSMS(mux, p)
	}
}

// registerCore 挂载号池 / 账单 / 套餐接口；p 为接口前缀。
func (s *Server) registerCore(mux *http.ServeMux, p string) {
	mux.HandleFunc("GET "+p+"/overview", s.overview)
	mux.HandleFunc("GET "+p+"/accounts", s.listAccounts)
	mux.HandleFunc("POST "+p+"/accounts", s.addAccount)
	mux.HandleFunc("PATCH "+p+"/accounts/{id}", s.patchAccount)
	mux.HandleFunc("DELETE "+p+"/accounts/{id}", s.deleteAccount)
	mux.HandleFunc("POST "+p+"/accounts/{id}/reset", s.resetAccount)
	mux.HandleFunc("POST "+p+"/accounts/{id}/test", s.testAccount)
	mux.HandleFunc("POST "+p+"/strategy", s.setStrategy)
	mux.HandleFunc("GET "+p+"/models", s.models)
	mux.HandleFunc("GET "+p+"/billing", s.billing)
	mux.HandleFunc("GET "+p+"/usage", s.usage)
	mux.HandleFunc("GET "+p+"/requests", s.requests)
	mux.HandleFunc("GET "+p+"/plan", s.plan)
}

// callerToken 取出下游密钥（Authorization: Bearer 或 x-api-key）。
func callerToken(r *http.Request) string {
	auth := r.Header.Get("Authorization")
	token := ""
	if len(auth) > 7 && strings.EqualFold(auth[:7], "bearer ") {
		token = strings.TrimSpace(auth[7:])
	}
	if token == "" {
		token = strings.TrimSpace(r.Header.Get("x-api-key"))
	}
	return token
}

func (s *Server) authorized(r *http.Request) bool {
	expect := s.AdminKey
	if expect == "" {
		expect = s.LocalKey
	}
	if expect == "" {
		host := r.RemoteAddr
		if i := strings.LastIndex(host, ":"); i > 0 {
			host = host[:i]
		}
		return host == "127.0.0.1" || host == "::1" || host == "localhost"
	}
	return callerToken(r) == expect
}

// authorizedLocal 校验下游调用密钥：环境里的 LOCAL_KEY 或面板新建的调用密钥。
// 两者都没配置时一律拒绝 ——「没设 key」不能等价于「谁都能用 code 通道」。
func (s *Server) authorizedLocal(r *http.Request) bool {
	token := callerToken(r)
	if s.LocalKey != "" && token == s.LocalKey {
		return true
	}
	return s.Keys != nil && s.Keys.Verify(token)
}

// authorizedCode 是 /code 通道（/code/v1/*）的鉴权口径：
// 默认只认 ADMIN_KEY；SOPHTEAM_CODE_ALLOW_LOCAL_KEY=true 时才接受 LOCAL_KEY。
// 面板管理面与 /panel/api/code/run（dont_ask）始终只认 ADMIN_KEY。
func (s *Server) authorizedCode(r *http.Request) bool {
	if s.codeAdmin(r) {
		return true
	}
	return s.CodeAllowLocalKey && s.authorizedLocal(r)
}

// Code 管理接口禁止沿用通用管理面的本地身份回落。
func (s *Server) codeAdmin(r *http.Request) bool {
	return s.AdminKey != "" && callerToken(r) == s.AdminKey
}

func (s *Server) overview(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "admin 密钥不正确"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"stats":        s.Pool.Stats(),
		"model_matrix": s.Pool.ModelMatrix(),
		"strategy":     s.Pool.Strategy(),
		"strategies":   []string{pool.WeightedRandom, pool.RoundRobin, pool.SequentialExhaust},
		"now":          time.Now().UTC().Format(time.RFC3339),
	})
}

func (s *Server) listAccounts(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "admin 密钥不正确"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"accounts": s.Pool.View()})
}

type addRequest struct {
	APIKey      string   `json:"api_key"`
	Label       string   `json:"label"`
	BaseURL     string   `json:"base_url"`
	Kind        string   `json:"kind"`
	Enabled     *bool    `json:"enabled"`
	WeightScale *float64 `json:"weight_scale"`
	MaxInFlight *int     `json:"max_in_flight"`
}

func (s *Server) addAccount(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "admin 密钥不正确"})
		return
	}
	var req addRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.APIKey) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "api_key 必填"})
		return
	}
	a, err := s.Pool.Add(req.APIKey, req.Label, req.Enabled, req.WeightScale, req.MaxInFlight)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if req.BaseURL != "" || req.Kind != "" {
		base := ""
		if req.BaseURL != "" {
			base = upstream.Normalize(req.BaseURL)
		}
		a, _ = s.Pool.SetMeta(a.ID, base, req.Kind)
	}
	_ = s.Pool.Save(false)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "account": a.View(time.Now())})
}

type patchRequest struct {
	Label       *string  `json:"label"`
	BaseURL     string   `json:"base_url"`
	Kind        string   `json:"kind"`
	Enabled     *bool    `json:"enabled"`
	WeightScale *float64 `json:"weight_scale"`
	MaxInFlight *int     `json:"max_in_flight"`
}

func (s *Server) patchAccount(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "admin 密钥不正确"})
		return
	}
	id := r.PathValue("id")
	var req patchRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体必须是 JSON"})
		return
	}
	a, ok := s.Pool.Update(id, req.Label, req.Enabled, req.WeightScale, req.MaxInFlight)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "账号不存在"})
		return
	}
	if req.BaseURL != "" || req.Kind != "" {
		base := ""
		if req.BaseURL != "" {
			base = upstream.Normalize(req.BaseURL)
		}
		a, _ = s.Pool.SetMeta(id, base, req.Kind)
	}
	_ = s.Pool.Save(false)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "account": a.View(time.Now())})
}

func (s *Server) deleteAccount(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "admin 密钥不正确"})
		return
	}
	if !s.Pool.Remove(r.PathValue("id")) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "账号不存在"})
		return
	}
	_ = s.Pool.Save(false)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) resetAccount(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "admin 密钥不正确"})
		return
	}
	a, ok := s.Pool.Reset(r.PathValue("id"))
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "账号不存在"})
		return
	}
	_ = s.Pool.Save(false)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "account": a.View(time.Now())})
}

// testAccount 用指定模型真实调用一次，直接返回上游判定。
func (s *Server) testAccount(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "admin 密钥不正确"})
		return
	}
	a := s.Pool.Get(r.PathValue("id"))
	if a == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "账号不存在"})
		return
	}
	var req struct {
		Model string `json:"model"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = "GLM-5.2"
	}

	body, _ := json.Marshal(map[string]any{
		"model":      model,
		"messages":   []map[string]string{{"role": "user", "content": "Reply with exactly: OK"}},
		"max_tokens": 8,
		"stream":     false,
	})
	start := time.Now()
	httpReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost,
		a.Base(s.Upstream)+"/v1/chat/completions", strings.NewReader(string(body)))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+a.APIKey)

	resp, err := s.Client.Do(httpReq)
	elapsed := time.Since(start).Milliseconds()
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": "连接失败: " + err.Error(), "elapsed_ms": elapsed})
		return
	}
	defer resp.Body.Close()
	payload, _ := io.ReadAll(resp.Body)

	if resp.StatusCode == http.StatusOK {
		s.Pool.NoteSuccess(a, model, pool.Usage{})
		_ = s.Pool.Save(false)
		reply := ""
		var doc struct {
			Choices []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			} `json:"choices"`
		}
		if json.Unmarshal(payload, &doc) == nil && len(doc.Choices) > 0 {
			reply = doc.Choices[0].Message.Content
			if len(reply) > 40 {
				reply = reply[:40]
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": 200, "model": model, "reply": reply, "elapsed_ms": elapsed})
		return
	}

	act := s.Pool.NoteError(a, model, resp.StatusCode, string(payload))
	_ = s.Pool.Save(false)
	text := string(payload)
	if len(text) > 400 {
		text = text[:400]
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": false, "status": resp.StatusCode, "body": text,
		"action": act, "elapsed_ms": elapsed,
	})
}

func (s *Server) setStrategy(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "admin 密钥不正确"})
		return
	}
	var req struct {
		Strategy string `json:"strategy"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体必须是 JSON"})
		return
	}
	if err := s.Pool.SetStrategy(req.Strategy); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	_ = s.Pool.Save(false)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "strategy": s.Pool.Strategy()})
}

func (s *Server) models(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "admin 密钥不正确"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"model_matrix": s.Pool.ModelMatrix()})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// billing 返回组织余额；未配置平台凭据时给出明确原因而不是 500。
func (s *Server) billing(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "admin 密钥不正确"})
		return
	}
	if s.Platform == nil || !s.Platform.Configured() {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":     false,
			"reason": "未配置平台凭据（SOPHTEAM_PLATFORM_TOKEN / SOPHTEAM_ORG_ID）",
		})
		return
	}
	bal, err := s.Platform.Balance(r.Context())
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "reason": err.Error()})
		return
	}
	payload := map[string]any{"ok": true, "balance": bal}
	if s.Welfare != nil {
		if ac, rf, exp := s.Welfare.Client().Tokens(); true {
			sess := map[string]any{"has_access": ac != "", "has_refresh": rf != ""}
			if !exp.IsZero() {
				sess["expires_at"] = exp.Format(time.RFC3339)
			}
			payload["session"] = sess
		}
	}
	writeJSON(w, http.StatusOK, payload)
}

// usage 透传平台用量维度（stats / models / apikeys / members / detail）。
func (s *Server) usage(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "admin 密钥不正确"})
		return
	}
	if s.Platform == nil || !s.Platform.Configured() {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":     false,
			"reason": "未配置平台凭据（SOPHTEAM_PLATFORM_TOKEN / SOPHTEAM_ORG_ID）",
		})
		return
	}
	kind := r.URL.Query().Get("kind")
	if kind == "" {
		kind = "stats"
	}
	extra := url.Values{}
	for _, k := range []string{"pageNum", "pageSize", "startTime", "endTime"} {
		if v := r.URL.Query().Get(k); v != "" {
			extra.Set(k, v)
		}
	}
	raw, err := s.Platform.Usage(r.Context(), kind, extra)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "reason": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "kind": kind, "data": raw})
}

// plan 聚合 Coding Plan 数据。单项失败只影响该项，不拖垮整页。
func (s *Server) plan(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "admin 密钥不正确"})
		return
	}
	if s.Platform == nil || !s.Platform.Configured() {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":     false,
			"reason": "未配置平台凭据（SOPHTEAM_ORG_ID / 会话 token）",
		})
		return
	}
	ctx := r.Context()
	out := map[string]any{"ok": true, "errors": map[string]string{}}
	errs := out["errors"].(map[string]string)

	if acc, err := s.Platform.PlanAccount(ctx); err != nil {
		errs["account"] = err.Error()
	} else {
		out["account"] = acc
	}
	if rw, err := s.Platform.PlanRewards(ctx); err != nil {
		errs["rewards"] = err.Error()
	} else {
		out["rewards"] = rw
	}
	if keys, err := s.Platform.PlanKeys(ctx); err != nil {
		errs["keys"] = err.Error()
	} else {
		out["keys"] = keys
	}
	for _, what := range []string{"packs", "plans", "usage"} {
		if raw, err := s.Platform.PlanRaw(ctx, what); err != nil {
			errs[what] = err.Error()
		} else {
			out[what] = raw
		}
	}
	if len(errs) == 0 {
		delete(out, "errors")
	}
	writeJSON(w, http.StatusOK, out)
}

// requests 返回请求级明细与累计聚合。
//
// 池的台账只有聚合数字，排障时无法定位单次请求；这里回答
// 「这次调用用了哪个号、换了几次号、为什么失败」。
func (s *Server) requests(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "admin 密钥不正确"})
		return
	}
	q := r.URL.Query()
	if s.ReqLog == nil {
		writeJSON(w, http.StatusOK, map[string]any{"enabled": false, "entries": []any{}, "channels": s.channelOverview()})
		return
	}
	limit := 100
	if n, err := strconv.Atoi(q.Get("limit")); err == nil && n > 0 && n <= 2000 {
		limit = n
	}
	f := reqlog.Filter{
		Channel:   q.Get("channel"),
		Model:     q.Get("model"),
		AccountID: q.Get("account"),
		OnlyError: q.Get("errors") == "1",
	}
	st := s.ReqLog.Stats()
	writeJSON(w, http.StatusOK, map[string]any{
		"enabled":    true,
		"entries":    s.ReqLog.Recent(limit, f),
		"stats":      st,
		"top_models": st.TopModels(10),
		"channels":   s.channelOverview(),
	})
}

// channelOverview 三种调用方式（本质是三个池）的实时概览。
//
//	v1   /v1/*             号池：stkp- / 3ae_ / 服务密钥
//	code /code、/code/v1/* Code 池：设备授权 → 租约 → SAT，耗 SOPHTEAM_CODE 额度
//	sat  /sat/v1/*         SAT 直连：实验通道，默认关闭
//
// 会话池（Web 登录态）不直接参与推理调用，只服务福利 / 增长 / 只读管理面。
func (s *Server) channelOverview() []map[string]any {
	ks := pool.Stats{}
	if s.Pool != nil {
		ks = s.Pool.Stats()
	}
	code := map[string]any{
		"id": "code", "name": "Code 池 · SAT", "route": "/code、/code/v1/*",
		"proto": "SophCode 引擎 / OpenAI 兼容前门", "billing": "SOPHTEAM_CODE 额度（credits）",
		"desc":      "设备授权 → 租约 → SAT；与服务密钥是两套凭证，互不通用",
		"logged_in": false,
	}
	if s.SAT != nil {
		st := s.SAT.Status()
		code["logged_in"] = st["logged_in"]
		if v, ok := st["access_token_expired"]; ok {
			code["access_token_expired"] = v
		}
		if v, ok := st["access_token_expires_at"]; ok {
			code["access_token_expires_at"] = v
		}
		if v, ok := st["sat"]; ok {
			code["sat"] = v
		}
	}
	return []map[string]any{
		{
			"id": "v1", "name": "号池 · API Key", "route": "/v1/*",
			"proto":    "OpenAI Chat / Anthropic Messages / Responses",
			"billing":  "stkp- 订阅额度 · 3ae_/服务密钥 按量余额",
			"desc":     "密钥池按状态机调度，401/402/403/5xx 分类型处置",
			"accounts": ks.Accounts, "healthy": ks.Healthy, "cooling": ks.Cooling, "disabled": ks.Disabled,
		},
		code,
		{
			"id": "sat", "name": "SAT 直连", "route": "/sat/v1/*",
			"proto": "实验通道（默认关闭，返回 501）", "billing": "SOPHTEAM_CODE 额度",
			"desc": "SAT 不是网关 Bearer，中继凭证未开通；仅在 SOPHTEAM_SAT_RELAY_PROXY=true 时启用",
		},
	}
}
