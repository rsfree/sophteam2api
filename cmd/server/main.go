// Command server 启动 sophteam2api：SophCode 引擎 + 多账号 Code 池（SAT 凭证）。
//
// 本服务只承载 Code 池：/code/v1/*（OpenAI 兼容前门）、/code（网页客户端）与
// /panel/（管理面板）。号池、福利中心、会话池、套餐、账单等接口已移除。
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/rsfree/sophteam2api/internal/agent"
	"github.com/rsfree/sophteam2api/internal/api"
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

// version 由构建时注入：-ldflags "-X main.version=vX.Y.Z"
var version = "dev"

type config struct {
	PlatformBase string // 平台业务域（Code 凭证设备授权 / 额度快照）
	LocalKey     string
	AdminKey     string
	Host         string
	Port         int

	// SAT 设备授权 + 运行时租约（Code 池凭证来源）
	SATState   string
	SATAPIBase string
	SATRelay   string
	SATWork    string
	SATVersion string

	// Code 池后台保活
	CodePoolKeepAlive     time.Duration
	CodePoolKeepAliveLead time.Duration
	// CodePoolCooldownExhausted 402 quota_exhausted 的冷却时长（默认 6h）
	CodePoolCooldownExhausted time.Duration
	// CodePoolCooldownMax 指数退避的冷却上限（默认 24h）
	CodePoolCooldownMax time.Duration
	// CodePoolMode / CodePoolBatch 选号调度策略：fill 紧着一个号刷 / rr 窗口内轮询；
	// batch 为调度窗口大小（前 N 个可用号参与调度）。面板保存过的值优先。
	CodePoolMode  string
	CodePoolBatch int
	// WebRefresh Web 会话保活 + 额度快照自动刷新间隔（0 关闭）：只用调度窗口内
	// 存了 refreshToken 的账号，refreshToken 换新并顺带查一次余额。
	WebRefresh time.Duration

	// SophCode 编码代理
	CodeEngine     string
	CodeWorkDir    string
	CodeModel      string
	CodePermission string
	// CodeClearSystemPrompt 抹掉引擎自带的 Qoder 人设。
	CodeClearSystemPrompt bool
	CodeSystemPrompt      string
	CodeDisableTools      bool
	// CodeContextWindow / CodeMaxOutputTokens：--context-window 与
	// --settings(model.preferences.*.maxTokens)，默认 1M / 32000。
	CodeContextWindow   int
	CodeMaxOutputTokens int
	CodeTimeout         time.Duration

	// /code/v1 投影策略（安全与成本边界）
	ChatWorkRoot      string
	CodeAllowLocalKey bool
	ChatPermission    string
	ChatMaxPrice      float64
	ChatRPM           int
	// /code/v1 多轮会话复用（prompt cache）池参数：空闲 TTL 秒数 / 会话数上限。
	ChatSessionTTL time.Duration
	ChatSessionMax int

	// SophTeam Agent 通道（/agent/v1）：账号池状态文件（Web 会话 + Agent 列表）、
	// 团队域基址、默认模型、单次对话超时。
	AgentState   string
	AgentBase    string
	AgentModel   string
	AgentTimeout time.Duration
	// AgentEnabled Agent 通道总开关（SOPHTEAM_AGENT_ENABLED，默认 true）。
	// false = 暂停：不建 Agent 池、不读 agent-accounts.json（不碰里面的 Web 会话 / 不轮换
	// refreshToken）、/agent/v1 与面板 Agent 接口返回 503 agent_paused、面板隐藏 Agent 通道视图。
	// 状态文件保持原样，改回 true 重启即恢复（恢复后若账号被禁用需在面板重新启用）。
	AgentEnabled bool

	// KeysFile 下游 API 密钥（面板「API 密钥」）存储文件；默认 data/keys.json。
	KeysFile string
	// RedirectsFile 模型重定向规则（面板「模型重定向」）存储文件；默认 data/redirects.json。
	RedirectsFile string
	ReqLogSize    int

	// 福利中心（最小范围：签到 + 领奖 + 提现到余额）。SOPHTEAM_WELFARE_AUTO 同时控制
	// 自动签到与自动领奖；SOPHTEAM_WELFARE_WITHDRAW 控制自动提现（余额>0 时全部提现到组织余额）。
	WelfareState    string
	WelfareAuto     bool
	WelfareHour     int
	WelfareClaimMin int
	WelfareWithdraw bool
	// SessionToken / RefreshToken 旧的静态 Web 会话（.env SOPHTEAM_SESSION_TOKEN / REFRESH_TOKEN）：
	// 只在 welfare.json 里没有任何会话时兜底，绝不覆盖状态文件里轮换后的有效会话。
	SessionToken string
	RefreshToken string
}

func main() {
	loadDotEnv(".env")
	cfg := loadConfig()

	reqLog := reqlog.New(cfg.ReqLogSize)
	errStats := errstats.New()

	// 下游 API 密钥（面板「API 密钥」页）：只存 sha256，明文仅创建时返回一次。
	keyStore := clientkeys.New(cfg.KeysFile)
	if err := keyStore.Load(); err != nil {
		log.Printf("[keys] 读取 %s 失败: %v", cfg.KeysFile, err)
	}
	log.Printf("[keys] 下游 API 密钥 %d 把（%s）", keyStore.Stats()["total"], cfg.KeysFile)

	// 模型重定向（面板「模型重定向」页）：客户端模型名 → 引擎目录里的模型名，保存即生效。
	redirectStore := modelredirect.New(cfg.RedirectsFile)
	if err := redirectStore.Load(); err != nil {
		log.Printf("[redirects] 读取 %s 失败: %v", cfg.RedirectsFile, err)
	}
	log.Printf("[redirects] 模型重定向 %d 条（%s）", redirectStore.Len(), cfg.RedirectsFile)

	// SAT 通道：设备授权一次，之后按请求签发短期凭证调用推理。
	satSvc := sat.New(sat.Config{
		APIBase:       cfg.SATAPIBase,
		RelayBase:     cfg.SATRelay,
		StatePath:     cfg.SATState,
		Workspace:     cfg.SATWork,
		ClientVersion: cfg.SATVersion,
		HTTP:          &http.Client{Timeout: 60 * time.Second},
		Logf:          log.Printf,
	})
	if err := satSvc.Load(); err != nil {
		log.Printf("[sat] 读取状态失败: %v", err)
	}
	// Code 池：主账号 = 现有 satSvc（data/sat.json），其余账号各自独立 state 文件。
	codePool := codepool.New(filepath.Dir(cfg.SATState), sat.Config{
		APIBase:       cfg.SATAPIBase,
		RelayBase:     cfg.SATRelay,
		Workspace:     cfg.SATWork,
		ClientVersion: cfg.SATVersion,
		HTTP:          &http.Client{Timeout: 60 * time.Second},
		Logf:          log.Printf,
	}, satSvc, "")
	codePool.SetLogf(log.Printf)
	// 调度策略 env 默认（fill + batch 1）；索引里若存过面板设置，Load 会覆盖它。
	codePool.SetScheduleDefaults(cfg.CodePoolMode, cfg.CodePoolBatch)
	if err := codePool.Load(); err != nil {
		log.Printf("[codepool] 载入账号索引失败: %v", err)
	}
	{
		mode, batch := codePool.Schedule()
		log.Printf("[codepool] 调度策略 mode=%s batch=%d", mode, batch)
	}
	// 402 quota_exhausted 冷却时长（预付余额为 0 的号不是瞬时限流；默认 6h，避免每 10 分钟全池扫一遍）。
	codePool.SetCooldownExhausted(cfg.CodePoolCooldownExhausted)
	codePool.SetCooldownMax(cfg.CodePoolCooldownMax)
	// Code 池后台保活：每 interval 检查一次，access_token 临近过期（≤lead）或已过期才用 refresh_token 续期。
	if cfg.CodePoolKeepAlive > 0 {
		codePool.StartKeepAlive(context.Background(), cfg.CodePoolKeepAlive, cfg.CodePoolKeepAliveLead)
		log.Printf("[codepool] 保活已启动 interval=%s lead=%s", cfg.CodePoolKeepAlive, cfg.CodePoolKeepAliveLead)
	}

	// SophTeam Agent 池（/agent/v1 上游）：账号 = 官网 Web 会话，每个 Agent 是并发工作单元；
	// 消耗账户信控额度（SOPHTEAM，¥100），与 Code 通道两套账。
	// 暂停（SOPHTEAM_AGENT_ENABLED=false）时不建池、不读状态文件：不碰 agent-accounts.json
	// 里的 Web 会话（不轮换 refreshToken），/agent/v1 与面板 Agent 接口返回 503 agent_paused。
	var agentPool *agent.Pool
	if cfg.AgentEnabled {
		agentPool = agent.NewPool(cfg.AgentState, agent.Config{
			TeamBase:     cfg.AgentBase,
			PlatformBase: cfg.PlatformBase,
			HTTP:         &http.Client{Timeout: 45 * time.Second},
			Logf:         log.Printf,
		})
		if err := agentPool.Load(); err != nil {
			log.Printf("[agent] 载入账号状态失败: %v", err)
		}
		st := agentPool.Stats()
		log.Printf("[agent] 账号 %d（启用 %d）· Agent %d（空闲 %d）· 状态文件 %s",
			st["accounts"], st["enabled"], st["agents"], st["idle"], cfg.AgentState)
	} else {
		log.Printf("[agent] Agent 通道已暂停（SOPHTEAM_AGENT_ENABLED=false）：不加载账号，/agent/v1 返回 503 agent_paused")
	}

	// 福利中心（签到 + 领奖 + 提现到余额）：官网 Web 会话 JWT（data/welfare.json，0600；
	// refreshToken 一次性轮换，刷新即写回）。调度见 welfare.RunScheduler。
	welfareSvc := welfare.New(welfare.Config{
		Base:          cfg.PlatformBase,
		HTTP:          &http.Client{Timeout: 30 * time.Second},
		AutoCheckIn:   cfg.WelfareAuto,
		CheckInHour:   cfg.WelfareHour,
		AutoClaim:     cfg.WelfareAuto,
		ClaimInterval: time.Duration(cfg.WelfareClaimMin) * time.Minute,
		AutoWithdraw:  cfg.WelfareWithdraw,
		Logf:          log.Printf,
	}, cfg.WelfareState)
	if err := welfareSvc.Load(); err != nil {
		log.Printf("[welfare] 读取状态失败: %v", err)
	}
	if !welfareSvc.HasSession() && (cfg.SessionToken != "" || cfg.RefreshToken != "") {
		// 只有状态文件里没会话时才用 .env 的静态会话兜底（旧 token 多半已随轮换失效）。
		welfareSvc.Client().SetTokens(cfg.SessionToken, cfg.RefreshToken, time.Time{})
	}
	{
		ws := welfareSvc.WebSession()
		log.Printf("[welfare] 会话=%v（access=%v refresh=%v）· 自动签到=%v（%02d:00）自动领取=%v（每 %dm）自动提现=%v · 状态文件 %s",
			welfareSvc.HasSession(), ws.HasAccess, ws.HasRefresh, cfg.WelfareAuto, cfg.WelfareHour,
			cfg.WelfareAuto, cfg.WelfareClaimMin, cfg.WelfareWithdraw, cfg.WelfareState)
	}

	// 编码代理：官方 SophCode 引擎 + 服务账号凭证（= Sophcode 页签同一条链路）。
	codeRunner := code.New(code.Config{
		EnginePath:        cfg.CodeEngine,
		DefaultWorkDir:    cfg.CodeWorkDir,
		DefaultModel:      cfg.CodeModel,
		PermissionMode:    cfg.CodePermission,
		ClearSystemPrompt: cfg.CodeClearSystemPrompt,
		SystemPrompt:      cfg.CodeSystemPrompt,
		DisableTools:      cfg.CodeDisableTools,
		ContextWindow:     cfg.CodeContextWindow,
		MaxOutputTokens:   cfg.CodeMaxOutputTokens,
		Timeout:           cfg.CodeTimeout,
		SAT:               codePool,
		Logf:              log.Printf,
	})

	apiSrv := &api.Server{
		AdminKey:          cfg.AdminKey,
		LocalKey:          cfg.LocalKey,
		Client:            &http.Client{Timeout: 60 * time.Second},
		StartedAt:         time.Now(),
		SAT:               satSvc,
		CodePool:          codePool,
		Code:              codeRunner,
		Onboard:           onboard.NewClient(cfg.PlatformBase, &http.Client{Timeout: 45 * time.Second}),
		Agent:             agentPool,
		AgentDefaultModel: cfg.AgentModel,
		AgentTimeout:      cfg.AgentTimeout,
		ReqLog:            reqLog,
		ErrStats:          errStats,
		Keys:              keyStore,
		Redirects:         redirectStore,
		Welfare:           welfareSvc,
		CodeAllowLocalKey: cfg.CodeAllowLocalKey,
		Chat: api.ChatPolicy{
			WorkRoot:   cfg.ChatWorkRoot,
			Permission: cfg.ChatPermission,
			MaxPrice:   cfg.ChatMaxPrice,
			RPM:        cfg.ChatRPM,
		},
		ChatSessionTTL: cfg.ChatSessionTTL,
		ChatSessionMax: cfg.ChatSessionMax,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":            true,
			"version":       version,
			"codepool":      codePool.Stats(),
			"agent":         agentHealth(agentPool),
			"chat_sessions": apiSrv.ChatSessionStats(),
			"reqlog":        reqLog.Stats(),
			"keys":          keyStore.Stats(),
			"redirects":     map[string]any{"count": redirectStore.Len()},
			"uptime":        int(time.Since(apiSrv.StartedAt).Seconds()),
		})
	})
	apiSrv.Register(mux)
	api.RegisterChatCompat(mux, apiSrv)
	api.RegisterAgentCompat(mux, apiSrv)

	// 官网 Web 会话保活 + 额度快照自动刷新：只刷调度窗口内、存了 refreshToken 的账号
	// （refreshToken 一次性轮换 → 立即落盘 → 查一次余额写快照）。0 关闭。
	if cfg.WebRefresh > 0 {
		apiSrv.StartWebQuotaRefresh(context.Background(), cfg.WebRefresh)
		log.Printf("[webrefresh] Web 会话自动刷新已启动 interval=%s（仅调度窗口内有 refreshToken 的账号）", cfg.WebRefresh)
	}

	addr := cfg.Host + ":" + strconv.Itoa(cfg.Port)
	srv := &http.Server{
		Addr:              addr,
		Handler:           withRecover(logRequest(mux)),
		ReadHeaderTimeout: 30 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// 福利中心调度：到点自动签到 → 领奖 → 提现到余额（每分钟检查一次，见 welfare.RunScheduler）。
	go welfareSvc.RunScheduler(ctx)

	agentNote := "Agent 已暂停"
	if agentPool != nil {
		agentNote = "Agent 账号 " + strconv.Itoa(agentPool.Stats()["accounts"].(int))
	}
	go func() {
		log.Printf("sophteam2api 监听 http://%s（Code 池账号 %d · %s）",
			addr, codePool.Stats()["total"], agentNote)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("HTTP 服务退出: %v", err)
		}
	}()

	<-ctx.Done()
	log.Printf("收到退出信号，正在关闭…")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
	log.Printf("已退出")
}

// agentHealth 是 /healthz 的 agent 段：Agent 池已暂停（SOPHTEAM_AGENT_ENABLED=false）时
// 只回 {"paused": true}（面板据此隐藏 Agent 通道视图），启用时回池统计。
func agentHealth(p *agent.Pool) map[string]any {
	if p == nil {
		return map[string]any{"paused": true}
	}
	return p.Stats()
}

func loadConfig() config {
	c := config{
		PlatformBase: strings.TrimRight(envOr("SOPHTEAM_PLATFORM_BASE", onboard.DefaultBase), "/"),
		LocalKey:     envOr("SOPHTEAM_LOCAL_KEY", ""),
		AdminKey:     envOr("SOPHTEAM_ADMIN_KEY", ""),
		Host:         envOr("SOPHTEAM_HOST", "127.0.0.1"),
		Port:         envInt("SOPHTEAM_PORT", 8788),

		SATState:   envOr("SOPHTEAM_SAT_STATE", "data/sat.json"),
		SATAPIBase: strings.TrimRight(envOr("SOPHTEAM_SAT_API_BASE", sat.DefaultAPIBase), "/"),
		SATVersion: envOr("SOPHTEAM_SAT_CLIENT_VERSION", sat.DefaultClientVersion),
		SATWork:    envOr("SOPHTEAM_SAT_WORKSPACE", cwdOr("/")),

		CodePoolKeepAlive:         envDuration("SOPHTEAM_CODEPOOL_KEEPALIVE", 30*time.Minute),
		CodePoolKeepAliveLead:     envDuration("SOPHTEAM_CODEPOOL_KEEPALIVE_LEAD", 15*time.Minute),
		CodePoolCooldownExhausted: envDuration("SOPHTEAM_CODEPOOL_COOLDOWN_EXHAUSTED", 6*time.Hour),
		CodePoolCooldownMax:       envDuration("SOPHTEAM_CODEPOOL_COOLDOWN_MAX", 24*time.Hour),
		CodePoolMode:              envOr("SOPHTEAM_CODEPOOL_MODE", codepool.ScheduleFill),
		CodePoolBatch:             envInt("SOPHTEAM_CODEPOOL_BATCH", 1),
		WebRefresh:                envDuration("SOPHTEAM_WEB_REFRESH", 30*time.Minute),

		CodeEngine:     envOr("SOPHTEAM_CODE_ENGINE", "/Applications/Sophteam.app/Contents/Resources/engine/sophcode-engine"),
		CodeWorkDir:    envOr("SOPHTEAM_CODE_WORKDIR", cwdOr("/tmp")),
		CodeModel:      envOr("SOPHTEAM_CODE_MODEL", "auto"),
		CodePermission: envOr("SOPHTEAM_CODE_PERMISSION", "dont_ask"),
		// 引擎默认带 Qoder 编码代理人设；ClearSystemPrompt 抹掉它。
		CodeClearSystemPrompt: envBool("SOPHTEAM_CODE_CLEAR_SYSTEM_PROMPT", false),
		CodeSystemPrompt:      os.Getenv("SOPHTEAM_CODE_SYSTEM_PROMPT"),
		CodeDisableTools:      envBool("SOPHTEAM_CODE_DISABLE_TOOLS", false),
		// 上下文窗口与最大输出 token 默认拉满（引擎目录：窗口档位 200K/400K/1M、maxOutputTokens=32000）。
		CodeContextWindow:   envInt("SOPHTEAM_CODE_CONTEXT_WINDOW", code.DefaultContextWindow),
		CodeMaxOutputTokens: envInt("SOPHTEAM_CODE_MAX_OUTPUT_TOKENS", code.DefaultMaxOutputTokens),
		CodeTimeout:         time.Duration(envInt("SOPHTEAM_CODE_TIMEOUT", 1800)) * time.Second,

		// /code/v1 投影：默认不开放工作目录头、强制只读、不限价不限流。
		ChatWorkRoot:      envOr("SOPHTEAM_CHAT_WORKROOT", ""),
		CodeAllowLocalKey: envBool("SOPHTEAM_CODE_ALLOW_LOCAL_KEY", false),
		ChatPermission:    envOr("SOPHTEAM_CHAT_PERMISSION", "plan"),
		ChatMaxPrice:      envFloat("SOPHTEAM_CHAT_MAX_PRICE", 0),
		ChatRPM:           envInt("SOPHTEAM_CHAT_RPM", 0),
		ChatSessionTTL:    time.Duration(envInt("SOPHTEAM_CHAT_SESSION_TTL", 600)) * time.Second,
		ChatSessionMax:    envInt("SOPHTEAM_CHAT_SESSION_MAX", 32),

		AgentState:   envOr("SOPHTEAM_AGENT_STATE", filepath.Join(filepath.Dir(envOr("SOPHTEAM_SAT_STATE", "data/sat.json")), "agent-accounts.json")),
		AgentBase:    envOr("SOPHTEAM_AGENT_BASE", agent.DefaultTeamBase),
		AgentModel:   envOr("SOPHTEAM_AGENT_MODEL", "GLM-5.3"),
		AgentTimeout: time.Duration(envInt("SOPHTEAM_AGENT_TIMEOUT", 300)) * time.Second,
		// Agent 通道总开关：false = 暂停（不加载账号、/agent/v1 返回 503 agent_paused、面板隐藏视图）
		AgentEnabled: envBool("SOPHTEAM_AGENT_ENABLED", true),

		KeysFile:      envOr("SOPHTEAM_KEYS_FILE", "data/keys.json"),
		RedirectsFile: envOr("SOPHTEAM_REDIRECTS_FILE", "data/redirects.json"),
		ReqLogSize:    envInt("SOPHTEAM_REQLOG_SIZE", 2000),

		// 福利中心（签到 + 领奖 + 提现到余额）：默认自动；状态文件默认 data/welfare.json。
		WelfareState:    envOr("SOPHTEAM_WELFARE_STATE", filepath.Join(filepath.Dir(envOr("SOPHTEAM_SAT_STATE", "data/sat.json")), "welfare.json")),
		WelfareAuto:     envBool("SOPHTEAM_WELFARE_AUTO", true),
		WelfareHour:     envInt("SOPHTEAM_WELFARE_CHECKIN_HOUR", 9),
		WelfareClaimMin: envInt("SOPHTEAM_WELFARE_CLAIM_MINUTES", 30),
		WelfareWithdraw: envBool("SOPHTEAM_WELFARE_WITHDRAW", true),
		SessionToken:    envOr("SOPHTEAM_SESSION_TOKEN", ""),
		RefreshToken:    envOr("SOPHTEAM_REFRESH_TOKEN", ""),
	}
	// 推理中继默认跟随主上游（SAT 中继地址）；可用 SOPHTEAM_SAT_RELAY_BASE 覆盖。
	c.SATRelay = strings.TrimRight(envOr("SOPHTEAM_SAT_RELAY_BASE", "https://www.sophnet.com/api/open-apis"), "/")
	return c
}

// loadDotEnv 极简 .env 解析：已存在的环境变量优先，不覆盖。
func loadDotEnv(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.Trim(strings.TrimSpace(v), `"'`)
		if _, exists := os.LookupEnv(k); !exists {
			_ = os.Setenv(k, v)
		}
	}
}

func cwdOr(def string) string {
	if wd, err := os.Getwd(); err == nil && wd != "" {
		return wd
	}
	return def
}

func envOr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func envFloat(key string, def float64) float64 {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f
		}
	}
	return def
}

func envBool(key string, def bool) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	switch v {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	}
	return def
}

func logRequest(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		if strings.HasPrefix(r.URL.Path, "/code/v1/") || strings.HasPrefix(r.URL.Path, "/agent/v1/") {
			log.Printf("%s %s %s", r.Method, r.URL.Path, time.Since(start).Round(time.Millisecond))
		}
	})
}

func withRecover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				log.Printf("panic: %v", rec)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":{"message":"internal error","code":"internal"}}`))
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// envDuration 读取 Go duration 格式的环境变量（如 "30m"、"0" 禁用），未设置或解析失败时用默认值。
func envDuration(key string, def time.Duration) time.Duration {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		log.Printf("[config] %s=%q 不是合法 duration，用默认 %s", key, v, def)
		return def
	}
	return d
}
