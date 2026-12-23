// Command server 启动 sophteam2api：SophNet OpenAPI 网关 + 多密钥账号池。
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/rsfree/sophteam2api/internal/api"
	"github.com/rsfree/sophteam2api/internal/clientkeys"
	"github.com/rsfree/sophteam2api/internal/code"
	"github.com/rsfree/sophteam2api/internal/codepool"
	"github.com/rsfree/sophteam2api/internal/modelredirect"
	"github.com/rsfree/sophteam2api/internal/onboard"
	"github.com/rsfree/sophteam2api/internal/platform"
	"github.com/rsfree/sophteam2api/internal/pool"
	"github.com/rsfree/sophteam2api/internal/proxy"
	"github.com/rsfree/sophteam2api/internal/reqlog"
	"github.com/rsfree/sophteam2api/internal/sat"
	"github.com/rsfree/sophteam2api/internal/sessions"
	"github.com/rsfree/sophteam2api/internal/sms"
	"github.com/rsfree/sophteam2api/internal/upstream"
	"github.com/rsfree/sophteam2api/internal/welfare"
)

// version 由构建时注入：-ldflags "-X main.version=vX.Y.Z"
var version = "dev"

type config struct {
	Upstream     string
	PlatformBase string // 平台业务域（福利/余额），与推理入口解耦
	APIKeys      string
	LocalKey     string
	AdminKey     string
	StateFile    string
	Strategy     string
	MaxRetry     int
	MaxInFlight  int
	Allowlist    map[string]bool
	// Aliases 别名 → 上游真实模型名，来自 SOPHTEAM_MODEL_ALIASES。
	Aliases map[string]string
	// RedirectsFile 面板维护的模型重定向落盘位置（JSON，0600）。
	RedirectsFile string
	Host          string
	Port          int
	Timeout       time.Duration
	PoolCfg       pool.Config

	// 福利中心
	SessionToken    string
	RefreshToken    string
	WelfareState    string
	WelfareAuto     bool
	WelfareHour     int
	WelfareClaimMin int
	WelfareModel    string
	OrgID           string

	// 会话池（团队域）
	TeamBase     string
	SessionsFile string
	KeysFile     string
	SMSBase      string
	SMSUser      string
	SMSPass      string
	SMSSID       string
	InviteToken  string
	SophteamBase string
	LoginFile    string

	// SAT 设备授权 + 运行时租约（替代客户端取 stak- 的路径）
	SATState      string
	SATAPIBase    string
	SATRelay      string
	SATWork       string
	SATVersion    string
	SATRelayProxy bool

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

	// StateKey 是 pool.json 里 api_key 的加密密钥（32 字节，base64 传入）。
	// 为空时保持旧的明文落盘行为并告警，避免升级即断号。
	StateKey []byte
}

func main() {
	loadDotEnv(".env")
	cfg := loadConfig()
	if len(cfg.StateKey) == 0 {
		log.Printf("[state] 未配置 SOPHTEAM_STATE_KEY：%s 仍以明文保存上游密钥", cfg.StateFile)
	}

	p := pool.New(cfg.PoolCfg, cfg.StateFile)
	if err := p.Load(); err != nil {
		// 密钥缺失/不匹配必须拒绝启动：空池跑起来后的一次 Save 会把密文文件
		// 覆盖成空文件，账号不可恢复。其余错误（文件损坏、不存在）沿用旧行为。
		if errors.Is(err, pool.ErrStateKeyMissing) || errors.Is(err, pool.ErrStateDecrypt) {
			log.Fatalf("[pool] 拒绝启动: %v", err)
		}
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("[pool] 读取状态失败（忽略，从空池启动）: %v", err)
		}
	}
	if n := p.BootstrapFromCSV(cfg.APIKeys); n > 0 {
		if err := p.Save(true); err != nil {
			log.Printf("[pool] 初始落盘失败: %v", err)
		}
	}
	// 配了 SOPHTEAM_STATE_KEY 且文件还是明文时，Load 会置 dirty；
	// 这里立刻落盘完成迁移，不等到下一次账号状态变化。
	if err := p.Save(false); err != nil {
		log.Printf("[pool] 状态迁移落盘失败: %v", err)
	}
	if len(p.All()) == 0 {
		log.Printf("[pool] 警告：账号池为空，请通过 /admin 或 SOPHTEAM_API_KEYS 添加账号")
	}

	// 下游调用密钥（面板新建的全局 key）：只存哈希，文件 0600。
	keyStore := clientkeys.New(cfg.KeysFile)
	if err := keyStore.Load(); err != nil {
		log.Printf("[keys] 读取调用密钥失败: %v", err)
	}

	// 模型重定向（面板维护的 /v1 客户端模型名 → 上游 id）：JSON 落盘，保存即生效。
	redirects := modelredirect.New(cfg.RedirectsFile)
	if err := redirects.Load(); err != nil {
		// 文件损坏不阻断启动：按空表运行，面板重新保存即可覆盖修复。
		log.Printf("[redirects] 读取模型重定向失败（按空表启动）: %v", err)
	}

	handler := proxy.New(p, cfg.Upstream, cfg.LocalKey, cfg.Allowlist, cfg.MaxRetry, cfg.Timeout)
	handler.Keys = keyStore
	handler.Aliases = cfg.Aliases
	handler.Redirects = redirects
	handler.SanitizeErrors = strings.EqualFold(envOr("SOPHTEAM_ERROR_FORMAT", "legacy"), "openai")
	reqLog := reqlog.New(envInt("SOPHTEAM_REQLOG_SIZE", 2000))
	handler.ReqLog = reqLog
	handler.Cache = proxy.NewCache(
		time.Duration(envInt("SOPHTEAM_CACHE_TTL", 0))*time.Second,
		envInt("SOPHTEAM_CACHE_SIZE", 500),
	)

	// 福利中心：签到 / 任务 / 邀请 / 交互会话。
	// 交互会话执行器走号池真实调用，确保上报的每一秒都对应一次成功的模型请求。
	welfareSvc := welfare.New(welfare.Config{
		Base:          cfg.PlatformBase,
		HTTP:          &http.Client{Timeout: 30 * time.Second},
		Model:         cfg.WelfareModel,
		AutoCheckIn:   cfg.WelfareAuto,
		CheckInHour:   cfg.WelfareHour,
		AutoClaim:     cfg.WelfareAuto,
		ClaimInterval: time.Duration(cfg.WelfareClaimMin) * time.Minute,
		Logf:          log.Printf,
	}, newChatFunc(p, cfg.Upstream, cfg.WelfareModel), cfg.WelfareState)
	if err := welfareSvc.Load(); err != nil {
		log.Printf("[welfare] 读取状态失败: %v", err)
	}
	if cfg.SessionToken != "" || cfg.RefreshToken != "" {
		welfareSvc.Client().SetTokens(cfg.SessionToken, cfg.RefreshToken, time.Time{})
	}

	// 平台只读能力（余额/用量）借道福利中心的会话：
	// refresh token 一次性轮换，两处独立续期会互相作废。
	platformSrv := &platform.Client{OrgID: cfg.OrgID, Fetch: welfareSvc.Client().GetRaw}

	// 会话池：额外导入的 Web 会话，用于多账号探活与增长域档案。
	// 福利主会话不在此列（它由 welfareSvc 独占续期）。
	sessionStore := sessions.New(cfg.SessionsFile)
	if err := sessionStore.Load(); err != nil {
		log.Printf("[sessions] 读取状态失败: %v", err)
	}
	teamClient := sessions.NewClient(cfg.TeamBase, &http.Client{Timeout: 25 * time.Second})

	// SAT 通道：设备授权一次，之后按请求签发短期凭证调用推理。
	// 与福利中心的 Web 会话完全独立（两套 refresh token，互不续期）。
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
	if err := codePool.Load(); err != nil {
		log.Printf("[codepool] 载入账号索引失败: %v", err)
	}
	// Code 池后台保活：每 interval 检查一次，access_token 临近过期（≤lead）或已过期才用 refresh_token 续期。
	kaInterval := envDuration("SOPHTEAM_CODEPOOL_KEEPALIVE", 30*time.Minute)
	kaLead := envDuration("SOPHTEAM_CODEPOOL_KEEPALIVE_LEAD", 15*time.Minute)
	if kaInterval > 0 {
		codePool.StartKeepAlive(context.Background(), kaInterval, kaLead)
		log.Printf("[codepool] 保活已启动 interval=%s lead=%s", kaInterval, kaLead)
	}

	satProxy := sat.NewProxy(satSvc, cfg.LocalKey, cfg.Allowlist, cfg.Timeout)
	satProxy.Logf = log.Printf
	satProxy.ReqLog = reqLog
	satProxy.Keys = keyStore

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
		Pool:       p,
		AdminKey:   cfg.AdminKey,
		LocalKey:   cfg.LocalKey,
		Upstream:   cfg.Upstream,
		Client:     &http.Client{Timeout: 60 * time.Second},
		StartedAt:  time.Now(),
		Welfare:    welfareSvc,
		Platform:   platformSrv,
		Sessions:   sessionStore,
		TeamClient: teamClient,
		SAT:        satSvc,
		CodePool:   codePool,
		Code:       codeRunner,
		Onboard:    onboard.NewClient(cfg.PlatformBase, &http.Client{Timeout: 45 * time.Second}),
		ReqLog:     reqLog,
		Keys:       keyStore,
		Redirects:  redirects,
		Aliases:    cfg.Aliases,
		Allowlist:  cfg.Allowlist,
		SMS: sms.New(sms.Config{
			Base: cfg.SMSBase, User: cfg.SMSUser, Pass: cfg.SMSPass, SID: cfg.SMSSID, Logf: log.Printf,
		}),
		InviteToken:       cfg.InviteToken,
		SophteamBase:      cfg.SophteamBase,
		LoginFile:         cfg.LoginFile,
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
		_, sessionStats := sessionStore.List()
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":            true,
			"version":       version,
			"upstream":      cfg.Upstream,
			"pool":          p.Stats(),
			"sessions":      sessionStats,
			"cache":         handler.Cache.Stats(),
			"chat_sessions": apiSrv.ChatSessionStats(),
			"reqlog":        reqLog.Stats(),
			"keys":          keyStore.Stats(),
			// 状态文件是否加密落盘：未配 SOPHTEAM_STATE_KEY 时为 false，面板可直接看到。
			"state_encrypted": len(cfg.StateKey) > 0,
			"uptime":          int(time.Since(apiSrv.StartedAt).Seconds()),
			"counters": map[string]any{
				"requests":        handler.Requests,
				"retries":         handler.Retries,
				"upstream_errors": handler.UpstreamErrors,
			},
		})
	})
	mux.HandleFunc("GET /v1/models", handler.ServeModels)
	mux.HandleFunc("/v1/", handler.ServeV1)
	// SAT 通道：设备授权 + 租约可用，但 SAT 只对 Qoder Agent 有效。
	// 默认不开 /sat/v1 转发，避免把 401 伪装成「通道已就绪」。
	if cfg.SATRelayProxy {
		mux.HandleFunc("GET /sat/v1/models", satProxy.ServeModels)
		mux.HandleFunc("/sat/v1/", satProxy.ServeV1)
	} else {
		mux.HandleFunc("GET /sat/v1/models", sat.NotGateway())
		mux.HandleFunc("/sat/v1/", sat.NotGateway())
	}
	apiSrv.Register(mux)
	api.RegisterChatCompat(mux, apiSrv)

	addr := net_JoinHostPort(cfg.Host, cfg.Port)
	srv := &http.Server{
		Addr:              addr,
		Handler:           withRecover(logRequest(mux)),
		ReadHeaderTimeout: 30 * time.Second,
	}

	// 定期落盘
	stopSave := make(chan struct{})
	go func() {
		t := time.NewTicker(15 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				if err := p.Save(false); err != nil {
					log.Printf("[pool] 落盘失败: %v", err)
				}
			case <-stopSave:
				return
			}
		}
	}()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go welfareSvc.RunScheduler(ctx)

	go func() {
		log.Printf("sophteam2api 监听 http://%s（上游 %s，账号 %d）", addr, cfg.Upstream, len(p.All()))
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("HTTP 服务退出: %v", err)
		}
	}()

	<-ctx.Done()
	log.Printf("收到退出信号，正在关闭…")
	close(stopSave)
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
	welfareSvc.Stop()
	if err := p.Save(true); err != nil {
		log.Printf("[pool] 退出前落盘失败: %v", err)
	}
	if err := sessionStore.Save(); err != nil {
		log.Printf("[sessions] 退出前落盘失败: %v", err)
	}
	log.Printf("已退出")
}

func loadConfig() config {
	c := config{
		Upstream:      upstream.Normalize(envOr("SOPHTEAM_UPSTREAM", upstream.Default)),
		PlatformBase:  upstream.Normalize(envOr("SOPHTEAM_PLATFORM_BASE", welfare.DefaultBase)),
		APIKeys:       envOr("SOPHTEAM_API_KEYS", ""),
		LocalKey:      envOr("SOPHTEAM_LOCAL_KEY", ""),
		AdminKey:      envOr("SOPHTEAM_ADMIN_KEY", ""),
		StateFile:     envOr("SOPHTEAM_STATE_FILE", "data/pool.json"),
		Strategy:      envOr("SOPHTEAM_STRATEGY", pool.WeightedRandom),
		MaxRetry:      envInt("SOPHTEAM_MAX_RETRY", 3),
		MaxInFlight:   envInt("SOPHTEAM_MAX_IN_FLIGHT", 8),
		Host:          envOr("SOPHTEAM_HOST", "127.0.0.1"),
		Port:          envInt("SOPHTEAM_PORT", 8788),
		Timeout:       time.Duration(envInt("SOPHTEAM_TIMEOUT", 600)) * time.Second,
		Allowlist:     envSet("SOPHTEAM_MODEL_ALLOWLIST"),
		Aliases:       proxy.ParseAliases(os.Getenv("SOPHTEAM_MODEL_ALIASES")),
		RedirectsFile: envOr("SOPHTEAM_REDIRECTS_FILE", "data/redirects.json"),

		SessionToken:    envOr("SOPHTEAM_SESSION_TOKEN", ""),
		RefreshToken:    envOr("SOPHTEAM_REFRESH_TOKEN", ""),
		WelfareState:    envOr("SOPHTEAM_WELFARE_STATE", "data/welfare.json"),
		WelfareAuto:     envBool("SOPHTEAM_WELFARE_AUTO", true),
		WelfareHour:     envInt("SOPHTEAM_WELFARE_CHECKIN_HOUR", 9),
		WelfareClaimMin: envInt("SOPHTEAM_WELFARE_CLAIM_MINUTES", 30),
		WelfareModel:    envOr("SOPHTEAM_WELFARE_MODEL", "GLM-5.2"),
		OrgID:           envOr("SOPHTEAM_ORG_ID", ""),

		TeamBase:     strings.TrimRight(envOr("SOPHTEAM_TEAM_BASE", sessions.DefaultTeamBase), "/"),
		SessionsFile: envOr("SOPHTEAM_SESSIONS_FILE", "data/sessions.json"),

		SATState:      envOr("SOPHTEAM_SAT_STATE", "data/sat.json"),
		SATAPIBase:    strings.TrimRight(envOr("SOPHTEAM_SAT_API_BASE", sat.DefaultAPIBase), "/"),
		SATVersion:    envOr("SOPHTEAM_SAT_CLIENT_VERSION", sat.DefaultClientVersion),
		SATWork:       envOr("SOPHTEAM_SAT_WORKSPACE", cwdOr("/")),
		SATRelayProxy: envBool("SOPHTEAM_SAT_RELAY_PROXY", false),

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
		KeysFile:          envOr("SOPHTEAM_KEYS_FILE", "data/keys.json"),
		SMSBase:           envOr("SOPHTEAM_SMS_BASE", "https://api.haozhuma.com"),
		SMSUser:           envOr("SOPHTEAM_SMS_USER", ""),
		SMSPass:           envOr("SOPHTEAM_SMS_PASS", ""),
		SMSSID:            envOr("SOPHTEAM_SMS_SID", ""),
		InviteToken:       envOr("SOPHTEAM_INVITE_TOKEN", ""),
		SophteamBase:      envOr("SOPHTEAM_SOPHTEAM_BASE", "https://sophteam.com"),
		LoginFile:         envOr("SOPHTEAM_LOGIN_FILE", "data/accounts-login.json"),
		ChatWorkRoot:      envOr("SOPHTEAM_CHAT_WORKROOT", ""),
		CodeAllowLocalKey: envBool("SOPHTEAM_CODE_ALLOW_LOCAL_KEY", false),
		ChatPermission:    envOr("SOPHTEAM_CHAT_PERMISSION", "plan"),
		ChatMaxPrice:      envFloat("SOPHTEAM_CHAT_MAX_PRICE", 0),
		ChatRPM:           envInt("SOPHTEAM_CHAT_RPM", 0),
		ChatSessionTTL:    time.Duration(envInt("SOPHTEAM_CHAT_SESSION_TTL", 600)) * time.Second,
		ChatSessionMax:    envInt("SOPHTEAM_CHAT_SESSION_MAX", 32),
	}
	// 推理中继默认跟随主上游；两者是同一条链路的两个门牌。
	c.SATRelay = upstream.Normalize(envOr("SOPHTEAM_SAT_RELAY_BASE", c.Upstream))

	pc := pool.DefaultConfig()
	pc.Strategy = c.Strategy
	pc.DefaultMaxInFlight = c.MaxInFlight
	pc.BreakerThreshold = envInt("SOPHTEAM_BREAKER_THRESHOLD", pc.BreakerThreshold)
	pc.SoftRate = time.Duration(envInt("SOPHTEAM_SOFT_RATE", int(pc.SoftRate.Seconds()))) * time.Second
	pc.SoftRateMax = time.Duration(envInt("SOPHTEAM_SOFT_RATE_MAX", int(pc.SoftRateMax.Seconds()))) * time.Second
	pc.ModelBlockTTL = time.Duration(envInt("SOPHTEAM_MODEL_BLOCK_TTL", int(pc.ModelBlockTTL.Seconds()))) * time.Second
	pc.BalanceCooldown = time.Duration(envInt("SOPHTEAM_BALANCE_COOLDOWN", int(pc.BalanceCooldown.Seconds()))) * time.Second
	c.PoolCfg = pc

	// 状态文件加密密钥：32 字节 base64。缺失不是致命错误（保持旧的明文兼容），
	// 但配了之后 Save 会自动把明文迁移成密文。
	if raw := strings.TrimSpace(os.Getenv("SOPHTEAM_STATE_KEY")); raw != "" {
		key, err := pool.ParseStateKey(raw)
		if err != nil {
			log.Fatalf("[state] SOPHTEAM_STATE_KEY 无效: %v", err)
		}
		c.StateKey = key
		c.PoolCfg.StateKey = key
	}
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

// newChatFunc 构造交互会话的真实执行器：从号池取号并真实调用一次 chat/completions。
// 失败回写号池状态（冷却/熔断/模型台账），与推理链路同一套口径——
// 这样「交互会话」产生的用量是真实计费调用，而非伪造的上报。
func newChatFunc(p *pool.Pool, upstreamBase, defaultModel string) welfare.ChatFunc {
	client := &http.Client{Timeout: 120 * time.Second}
	return func(ctx context.Context, prompt string) error {
		model := defaultModel
		if model == "" {
			model = "GLM-5.2"
		}
		a := p.Pick(model, nil)
		if a == nil {
			return fmt.Errorf("号池没有可用于 %s 的账号", model)
		}
		if !p.Acquire(a) {
			return fmt.Errorf("账号 %s 并发已满", a.ID)
		}
		defer p.Release(a)

		payload, _ := json.Marshal(map[string]any{
			"model":      model,
			"messages":   []map[string]string{{"role": "user", "content": prompt}},
			"max_tokens": 32,
			"stream":     false,
		})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost,
			a.Base(upstreamBase)+"/v1/chat/completions", strings.NewReader(string(payload)))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+a.APIKey)

		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if resp.StatusCode != http.StatusOK {
			p.NoteError(a, model, resp.StatusCode, string(body))
			return fmt.Errorf("上游 %d: %s", resp.StatusCode, truncateStr(string(body), 160))
		}
		var doc struct {
			Usage struct {
				PromptTokens     int64 `json:"prompt_tokens"`
				CompletionTokens int64 `json:"completion_tokens"`
				TotalTokens      int64 `json:"total_tokens"`
			} `json:"usage"`
		}
		_ = json.Unmarshal(body, &doc)
		p.NoteSuccess(a, model, pool.Usage{
			PromptTokens:     doc.Usage.PromptTokens,
			CompletionTokens: doc.Usage.CompletionTokens,
			TotalTokens:      doc.Usage.TotalTokens,
		})
		return nil
	}
}

func truncateStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func envSet(key string) map[string]bool {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return nil
	}
	out := map[string]bool{}
	for _, part := range strings.Split(raw, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out[p] = true
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func net_JoinHostPort(host string, port int) string {
	return host + ":" + strconv.Itoa(port)
}

func logRequest(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		if strings.HasPrefix(r.URL.Path, "/v1/") {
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
