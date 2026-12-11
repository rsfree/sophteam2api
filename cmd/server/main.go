// Command server 启动 sophteam2api：SophNet OpenAPI 网关 + 多密钥账号池。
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
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/rsfree/sophteam2api/internal/api"
	"github.com/rsfree/sophteam2api/internal/pool"
	"github.com/rsfree/sophteam2api/internal/proxy"
)

// version 由构建时注入：-ldflags "-X main.version=vX.Y.Z"
var version = "dev"

type config struct {
	Upstream    string
	APIKeys     string
	LocalKey    string
	AdminKey    string
	StateFile   string
	Strategy    string
	MaxRetry    int
	MaxInFlight int
	Allowlist   map[string]bool
	Host        string
	Port        int
	Timeout     time.Duration
	PoolCfg     pool.Config
}

func main() {
	loadDotEnv(".env")
	cfg := loadConfig()

	p := pool.New(cfg.PoolCfg, cfg.StateFile)
	if err := p.Load(); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("[pool] 读取状态失败（忽略，从空池启动）: %v", err)
	}
	if n := p.BootstrapFromCSV(cfg.APIKeys); n > 0 {
		if err := p.Save(true); err != nil {
			log.Printf("[pool] 初始落盘失败: %v", err)
		}
	}
	if len(p.All()) == 0 {
		log.Printf("[pool] 警告：账号池为空，请通过 /admin 或 SOPHTEAM_API_KEYS 添加账号")
	}

	handler := proxy.New(p, cfg.Upstream, cfg.LocalKey, cfg.Allowlist, cfg.MaxRetry, cfg.Timeout)
	apiSrv := &api.Server{
		Pool:      p,
		AdminKey:  cfg.AdminKey,
		LocalKey:  cfg.LocalKey,
		Upstream:  cfg.Upstream,
		Client:    &http.Client{Timeout: 60 * time.Second},
		StartedAt: time.Now(),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":       true,
			"version":  version,
			"upstream": cfg.Upstream,
			"pool":     p.Stats(),
			"uptime":   int(time.Since(apiSrv.StartedAt).Seconds()),
			"counters": map[string]any{
				"requests":        handler.Requests,
				"retries":         handler.Retries,
				"upstream_errors": handler.UpstreamErrors,
			},
		})
	})
	mux.HandleFunc("GET /v1/models", handler.ServeModels)
	mux.HandleFunc("/v1/", handler.ServeV1)
	apiSrv.Register(mux)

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
	if err := p.Save(true); err != nil {
		log.Printf("[pool] 退出前落盘失败: %v", err)
	}
	log.Printf("已退出")
}

func loadConfig() config {
	c := config{
		Upstream:    envOr("SOPHTEAM_UPSTREAM", "https://www.sophnet.com/api/open-apis"),
		APIKeys:     envOr("SOPHTEAM_API_KEYS", ""),
		LocalKey:    envOr("SOPHTEAM_LOCAL_KEY", ""),
		AdminKey:    envOr("SOPHTEAM_ADMIN_KEY", ""),
		StateFile:   envOr("SOPHTEAM_STATE_FILE", "data/pool.json"),
		Strategy:    envOr("SOPHTEAM_STRATEGY", pool.WeightedRandom),
		MaxRetry:    envInt("SOPHTEAM_MAX_RETRY", 3),
		MaxInFlight: envInt("SOPHTEAM_MAX_IN_FLIGHT", 8),
		Host:        envOr("SOPHTEAM_HOST", "127.0.0.1"),
		Port:        envInt("SOPHTEAM_PORT", 8788),
		Timeout:     time.Duration(envInt("SOPHTEAM_TIMEOUT", 600)) * time.Second,
		Allowlist:   envSet("SOPHTEAM_MODEL_ALLOWLIST"),
	}

	pc := pool.DefaultConfig()
	pc.Strategy = c.Strategy
	pc.DefaultMaxInFlight = c.MaxInFlight
	pc.BreakerThreshold = envInt("SOPHTEAM_BREAKER_THRESHOLD", pc.BreakerThreshold)
	pc.SoftRate = time.Duration(envInt("SOPHTEAM_SOFT_RATE", int(pc.SoftRate.Seconds()))) * time.Second
	pc.SoftRateMax = time.Duration(envInt("SOPHTEAM_SOFT_RATE_MAX", int(pc.SoftRateMax.Seconds()))) * time.Second
	pc.ModelBlockTTL = time.Duration(envInt("SOPHTEAM_MODEL_BLOCK_TTL", int(pc.ModelBlockTTL.Seconds()))) * time.Second
	c.PoolCfg = pc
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
