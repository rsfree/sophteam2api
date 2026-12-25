// Package api 提供 Code 池管理面（JSON API + 内置面板）。
//
// 本服务只承载 Code 池：SophCode 引擎 + 多账号 SAT 凭证（/code/v1/* 与 /code）。
// 号池（/v1/*）、SAT 直连（/sat/v1/*）、福利 / 会话 / 套餐 / 账单等其它接口已移除。
package api

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rsfree/sophteam2api/internal/agent"
	"github.com/rsfree/sophteam2api/internal/clientkeys"
	"github.com/rsfree/sophteam2api/internal/code"
	"github.com/rsfree/sophteam2api/internal/codepool"
	"github.com/rsfree/sophteam2api/internal/errstats"
	"github.com/rsfree/sophteam2api/internal/modelredirect"
	"github.com/rsfree/sophteam2api/internal/onboard"
	"github.com/rsfree/sophteam2api/internal/reqlog"
	"github.com/rsfree/sophteam2api/internal/sat"
	"github.com/rsfree/sophteam2api/internal/welfare"
)

// Server 管理面。
type Server struct {
	AdminKey  string
	LocalKey  string
	Client    *http.Client
	StartedAt time.Time
	// SAT 主账号（data/sat.json）：Code 池第 0 个账号，与 CodePool 共享同一实例。
	SAT *sat.Service
	// Code 编码代理（官方 SophCode 引擎）。
	Code *code.Runner
	// Onboard 平台业务客户端（Code 凭证设备授权 + 额度快照）。
	Onboard *onboard.Client
	// Chat 是 /code/v1 投影策略（工作目录根、只读权限模式、成本上限、限流）。
	Chat ChatPolicy
	// ChatSessionTTL / ChatSessionMax：/code/v1 多轮会话池参数（0 时用默认 10m / 32）。
	ChatSessionTTL time.Duration
	ChatSessionMax int
	chatSessMu     sync.Mutex
	chatSessPool   *chatSessionPool
	// CodePool 多账号 Code 池（/code 与 /code/v1 的 SAT 来源）。
	CodePool *codepool.Pool
	// Agent SophTeam Agent 账号池（/agent/v1 的上游：Web 会话 → 团队域 Agent）。
	// 消耗账户信控额度（creditLimitScope=SOPHTEAM），与 Code 通道两套账。
	Agent *agent.Pool
	// AgentDefaultModel 请求未写 model（或写 auto）时用的默认模型名；空 = GLM-5.3。
	AgentDefaultModel string
	// AgentTimeout 单次 Agent 对话的超时（等待回复）；<=0 用 300s。
	AgentTimeout time.Duration
	// ErrStats Code 通道错误分布聚合器（面板「错误分布」的数据源）；nil = 不记录。
	ErrStats *errstats.Recorder
	// Keys 面板「API 密钥」里新建的下游调用密钥（data/keys.json，只存 sha256）；
	// 可调 /code/v1/*，不能调管理面。nil = 未启用（管理接口返回 503）。
	Keys *clientkeys.Store
	// Redirects 面板「模型重定向」规则（data/redirects.json）：客户端模型名 →
	// 引擎目录里的模型名，作用于 /code/v1 推理与 /code/v1/models 发现。nil = 未启用。
	Redirects *modelredirect.Store
	// Welfare 福利中心（签到 + 领奖 + 提现到余额）：官网 Web 会话 JWT（data/welfare.json）；
	// nil = 未启用（管理接口 503）。
	Welfare *welfare.Service
	// CodeAllowLocalKey 允许 /code/v1 同时接受环境里的 LOCAL_KEY（默认 false）。
	// 面板新建的 API 密钥不受此开关影响，始终可用于 /code/v1。
	CodeAllowLocalKey bool
	// ReqLog 请求级明细（排障用）；nil = 未启用
	ReqLog *reqlog.Log
	// thinkingRejectMu / thinkingRejects：动态学习到的「不支持关闭思考」模型别名
	// （首字母小写，仅限包内；静态表见 thinking.go）。
	thinkingRejectMu sync.Mutex
	thinkingRejects  map[string]bool
	// webRefreshMu 串行化官网 Web 会话的 refreshToken 轮换（一次性轮换，并发刷新会互相作废）：
	// 后台自动刷新与手动「补额度 / 批量补额度」共用这把锁。
	webRefreshMu sync.Mutex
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

// Register 挂载全部路由。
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
		s.registerCode(mux, p)
		s.registerCodeCredential(mux, p)
		s.registerStkp(mux, p)
		s.registerKeys(mux, p)
		s.registerRedirects(mux, p)
		s.registerAgent(mux, p)
		s.registerWelfare(mux, p)
	}
}

// registerCore 挂载请求日志接口；p 为接口前缀。
func (s *Server) registerCore(mux *http.ServeMux, p string) {
	mux.HandleFunc("GET "+p+"/requests", s.requests)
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

// authorizedLocal 校验下游调用密钥：环境里的 LOCAL_KEY 或面板「API 密钥」新建的
// 调用密钥（sk-…，启用状态才通过；命中即累加该密钥的使用计数）。
func (s *Server) authorizedLocal(r *http.Request) bool {
	token := callerToken(r)
	if token == "" {
		return false
	}
	if s.LocalKey != "" && token == s.LocalKey {
		return true
	}
	return s.Keys != nil && s.Keys.Verify(token)
}

// authorizedCode 是 /code 通道（/code/v1/*）的鉴权口径：
//   - ADMIN_KEY（管理密钥）：始终通过；
//   - 面板「API 密钥」新建并启用的下游密钥（sk-…）：始终通过（禁用/删除立即失效）；
//   - 环境里的 LOCAL_KEY：仅当 SOPHTEAM_CODE_ALLOW_LOCAL_KEY=true 时通过（兼容旧口径）。
//
// 面板管理面与 /panel/api/code/run（dont_ask）始终只认 ADMIN_KEY。
func (s *Server) authorizedCode(r *http.Request) bool {
	if s.codeAdmin(r) {
		return true
	}
	token := callerToken(r)
	if token == "" {
		return false
	}
	if s.Keys != nil && s.Keys.Verify(token) {
		return true
	}
	return s.CodeAllowLocalKey && s.LocalKey != "" && token == s.LocalKey
}

// Code 管理接口禁止沿用通用管理面的本地身份回落。
func (s *Server) codeAdmin(r *http.Request) bool {
	return s.AdminKey != "" && callerToken(r) == s.AdminKey
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// requests 返回 Code 通道请求级明细与累计聚合。
//
// 请求日志回答「这次调用用了哪个 Code 池账号、用了多久、失败原因是什么」；
// 账号取选号槽记录的实际绑定账号（account_id / account_label）。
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

// channelOverview 当前只有 Code 池一条通道（/code、/code/v1/*）。
func (s *Server) channelOverview() []map[string]any {
	code := map[string]any{
		"id": "code", "name": "Code 池 · SAT", "route": "/code/v1/*",
		"proto": "SophCode 引擎 / OpenAI 兼容前门", "billing": "SOPHTEAM_CODE 额度（credits）",
		"desc": "设备授权 → 租约 → SAT；多账号轮询，失败冷却换号", "logged_in": false,
	}
	if s.CodePool != nil {
		st := s.CodePool.Stats()
		code["accounts"] = st["total"]
		code["enabled"] = st["enabled"]
		code["logged_in"] = st["logged_in"]
		code["cooling"] = st["cooling"]
		code["requests"] = st["requests"]
	} else if s.SAT != nil {
		st := s.SAT.Status()
		code["logged_in"] = st["logged_in"]
	}
	return []map[string]any{code}
}
