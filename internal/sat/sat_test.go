package sat

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeControl 复刻控制面的最小行为。
type fakeControl struct {
	devicePolls  atomic.Int32
	leaseCalls   atomic.Int32
	satCalls     atomic.Int32
	refreshCalls atomic.Int32
	activeRT     atomic.Value // 当前有效的 refresh_token；轮换后旧值作废
	lastAuth     atomic.Value
	lastEpoch    atomic.Value
	lastWSHash   atomic.Value
	lastClient   atomic.Value
}

func (f *fakeControl) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/open-apis/sophcode-cli/auth/device", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"device_code":      "dev-1",
			"user_code":        "ABCD-EFGH",
			"verification_uri": "https://sophnet.com/authorize.html",
			"expires_in":       600,
			"interval":         5,
		})
	})
	mux.HandleFunc("/api/open-apis/sophcode-cli/auth/device/token", func(w http.ResponseWriter, r *http.Request) {
		if f.devicePolls.Add(1) == 1 {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{"error": "authorization_pending"})
			return
		}
		writeJSON(w, map[string]any{"access_token": "at-1", "refresh_token": "rt-1", "expires_in": 3600})
	})
	mux.HandleFunc("/api/open-apis/sophcode-cli/auth/refresh", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			RefreshToken string `json:"refreshToken"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		want := "rt-1"
		if v, _ := f.activeRT.Load().(string); v != "" {
			want = v
		}
		// 真实语义：轮换后旧 refresh_token 立即作废，重放得到 expired_token。
		if body.RefreshToken != want {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{"error": "expired_token"})
			return
		}
		n := f.refreshCalls.Add(1) + 1 // 首次轮换得到 rt-2
		next := fmt.Sprintf("rt-%d", n)
		f.activeRT.Store(next)
		writeJSON(w, map[string]any{
			"access_token":  fmt.Sprintf("at-%d", n),
			"refresh_token": next,
			"expires_in":    3600,
		})
	})
	mux.HandleFunc("/api/open-apis/sophcode-cli/runtime/leases", func(w http.ResponseWriter, r *http.Request) {
		f.leaseCalls.Add(1)
		f.lastAuth.Store(r.Header.Get("Authorization"))
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.lastWSHash.Store(body["workspaceHash"])
		f.lastClient.Store(body["clientVersion"])
		writeJSON(w, map[string]any{
			"leaseId":        "lease-1",
			"leaseEpoch":     7,
			"sessionId":      body["sessionId"],
			"credentialMode": "SERVICE_ACCOUNT_CALLBACK",
			"expiresAt":      time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		})
	})
	mux.HandleFunc("/api/open-apis/sophcode-cli/runtime/leases/lease-1/qoder-token", func(w http.ResponseWriter, r *http.Request) {
		f.satCalls.Add(1)
		f.lastEpoch.Store(r.Header.Get("X-SophCode-Lease-Epoch"))
		writeJSON(w, map[string]any{"token": "sat-token", "expiresAt": time.Now().Add(10 * time.Minute).UnixMilli()})
	})
	return mux
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func newTestService(t *testing.T, apiBase string) *Service {
	t.Helper()
	dir := t.TempDir()
	svc := New(Config{
		APIBase:       apiBase,
		RelayBase:     apiBase,
		StatePath:     filepath.Join(dir, "sat.json"),
		Workspace:     "/tmp/ws",
		ClientVersion: "sophcode-cli/test",
		HTTP:          &http.Client{Timeout: 5 * time.Second},
	})
	if err := svc.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	return svc
}

func TestDeviceFlowRefreshAndLease(t *testing.T) {
	f := &fakeControl{}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	svc := newTestService(t, srv.URL)

	start, err := svc.StartDevice(context.Background())
	if err != nil {
		t.Fatalf("StartDevice: %v", err)
	}
	if start.DeviceCode != "dev-1" || start.Interval != 5 {
		t.Fatalf("设备码响应异常: %+v", start)
	}

	// 第一次轮询必须是 pending
	if err := svc.PollDevice(context.Background(), start.DeviceCode); !IsPending(err) {
		t.Fatalf("首次轮询应 pending，实际 %v", err)
	}
	if err := svc.PollDevice(context.Background(), start.DeviceCode); err != nil {
		t.Fatalf("第二次轮询应成功: %v", err)
	}
	if !svc.LoggedIn() {
		t.Fatal("授权后应处于已登录状态")
	}

	// 落盘后重新加载，token 应完整恢复
	svc2 := New(Config{APIBase: srv.URL, RelayBase: srv.URL, StatePath: svc.cfg.StatePath, Workspace: "/tmp/ws"})
	if err := svc2.Load(); err != nil {
		t.Fatalf("重载: %v", err)
	}
	if !svc2.LoggedIn() {
		t.Fatal("重载后应仍处于登录态")
	}
	if mode := fileMode(t, svc.cfg.StatePath); mode != 0o600 {
		t.Fatalf("状态文件权限应为 0600，实际 %o", mode)
	}

	lease, err := svc.EnsureLease(context.Background())
	if err != nil {
		t.Fatalf("EnsureLease: %v", err)
	}
	if lease.ID != "lease-1" || lease.Epoch != 7 {
		t.Fatalf("租约解析异常: %+v", lease)
	}
	if got := f.lastAuth.Load(); got != "Bearer at-1" {
		t.Fatalf("租约应携带控制面 token，实际 %v", got)
	}
	if got, _ := f.lastWSHash.Load().(string); len(got) != 64 {
		t.Fatalf("workspaceHash 应为 64 位 hex，实际 %q", got)
	}
	if got, _ := f.lastClient.Load().(string); got != "sophcode-cli/test" {
		t.Fatalf("clientVersion 未透传: %v", got)
	}

	tok, err := svc.SAT(context.Background())
	if err != nil {
		t.Fatalf("SAT: %v", err)
	}
	if tok != "sat-token" {
		t.Fatalf("SAT 内容异常: %q", tok)
	}
	if got, _ := f.lastEpoch.Load().(string); got != "7" {
		t.Fatalf("租约代次头缺失: %v", got)
	}

	// 未过期前应复用缓存，不再打上游
	if _, err := svc.SAT(context.Background()); err != nil {
		t.Fatalf("SAT 复用: %v", err)
	}
	if n := f.satCalls.Load(); n != 1 {
		t.Fatalf("SAT 应只签发一次，实际 %d", n)
	}
	if n := f.leaseCalls.Load(); n != 1 {
		t.Fatalf("租约应只申请一次，实际 %d", n)
	}

	// Invalidate 后应重新签发
	svc.InvalidateSAT()
	if _, err := svc.SAT(context.Background()); err != nil {
		t.Fatalf("重签 SAT: %v", err)
	}
	if n := f.satCalls.Load(); n != 2 {
		t.Fatalf("作废后应重签，实际 %d 次", n)
	}
}

func TestRefreshRotatesAndRejectsOldToken(t *testing.T) {
	f := &fakeControl{}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	svc := newTestService(t, srv.URL)

	// 直接注入已过期 token，触发刷新
	svc.st.RefreshToken = "rt-1"
	svc.st.AccessToken = "at-1"
	svc.st.ExpiresAt = time.Now().Add(-time.Minute).UnixMilli()

	tok, err := svc.accessToken(context.Background())
	if err != nil {
		t.Fatalf("accessToken: %v", err)
	}
	if tok != "at-2" {
		t.Fatalf("刷新后应拿到新 token，实际 %q", tok)
	}
	if svc.st.RefreshToken != "rt-2" {
		t.Fatalf("refresh token 应轮换为 rt-2，实际 %q", svc.st.RefreshToken)
	}
	if f.refreshCalls.Load() != 1 {
		t.Fatalf("刷新应调用一次，实际 %d", f.refreshCalls.Load())
	}
}

// refresh_token 一次性轮换：新值必须立刻落盘。
// 否则进程重启后磁盘上仍是已被服务端作废的旧 token，表现为「一重启就要重新授权」。
func TestRefreshPersistsRotatedToken(t *testing.T) {
	f := &fakeControl{}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()

	dir := t.TempDir()
	cfg := Config{
		APIBase:   srv.URL,
		RelayBase: srv.URL,
		StatePath: filepath.Join(dir, "sat.json"),
		Workspace: "/tmp/ws",
		HTTP:      &http.Client{Timeout: 5 * time.Second},
	}
	svc := New(cfg)
	if err := svc.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if err := svc.PollDevice(context.Background(), "dev-1"); !IsPending(err) {
		t.Fatalf("首次轮询应 pending: %v", err)
	}
	if err := svc.PollDevice(context.Background(), "dev-1"); err != nil {
		t.Fatalf("设备授权: %v", err)
	}

	if err := svc.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if got := svc.st.RefreshToken; got != "rt-2" {
		t.Fatalf("内存中应轮换为 rt-2，实际 %q", got)
	}

	// 模拟进程重启：从同一路径重建实例。
	restarted := New(cfg)
	if err := restarted.Load(); err != nil {
		t.Fatalf("重载: %v", err)
	}
	if got := restarted.st.RefreshToken; got != "rt-2" {
		t.Fatalf("磁盘未持久化轮换结果：重载得到 %q，期望 rt-2", got)
	}

	// 旧 token 已被服务端作废；重载后的实例必须还能继续刷新。
	restarted.st.AccessToken = "at-2"
	restarted.st.ExpiresAt = time.Now().Add(-time.Minute).UnixMilli()
	if _, err := restarted.accessToken(context.Background()); err != nil {
		t.Fatalf("重载后刷新失败: %v", err)
	}
	if got := restarted.st.RefreshToken; got != "rt-3" {
		t.Fatalf("第二次轮换应得到 rt-3，实际 %q", got)
	}
}

func TestProxyInjectsSATAndStripsPrefix(t *testing.T) {
	f := &fakeControl{}
	control := httptest.NewServer(f.handler())
	defer control.Close()

	var gotPath, gotAuth atomic.Value
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath.Store(r.URL.Path)
		gotAuth.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: ok\n\n")
	}))
	defer relay.Close()

	svc := New(Config{
		APIBase:   control.URL,
		RelayBase: relay.URL,
		StatePath: filepath.Join(t.TempDir(), "sat.json"),
		Workspace: "/tmp/ws",
		HTTP:      &http.Client{Timeout: 5 * time.Second},
	})
	_ = svc.Load()
	_ = svc.PollDevice(context.Background(), "dev-1") // 首次 pending
	_ = svc.PollDevice(context.Background(), "dev-1") // 授权完成

	p := NewProxy(svc, "sk-local", nil, 5*time.Second)
	req := httptest.NewRequest(http.MethodPost, "/sat/v1/chat/completions", strings.NewReader(`{"model":"GLM-5.2"}`))
	req.Header.Set("Authorization", "Bearer sk-local")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	p.ServeV1(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d: %s", rec.Code, rec.Body.String())
	}
	if got, _ := gotPath.Load().(string); got != "/v1/chat/completions" {
		t.Fatalf("路径未剥离 /sat 前缀: %q", got)
	}
	if got, _ := gotAuth.Load().(string); got != "Bearer sat-token" {
		t.Fatalf("未注入 SAT: %q", got)
	}
	if !strings.Contains(rec.Body.String(), "data: ok") {
		t.Fatalf("流式内容未透传: %q", rec.Body.String())
	}
}

func TestProxyRequiresLocalKeyAndLogin(t *testing.T) {
	svc := New(Config{APIBase: "http://127.0.0.1:1", RelayBase: "http://127.0.0.1:1", StatePath: filepath.Join(t.TempDir(), "sat.json")})
	_ = svc.Load()
	p := NewProxy(svc, "sk-local", nil, time.Second)

	rec := httptest.NewRecorder()
	p.ServeV1(rec, httptest.NewRequest(http.MethodPost, "/sat/v1/chat/completions", strings.NewReader("{}")))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("无密钥应 401，实际 %d", rec.Code)
	}

	req := httptest.NewRequest(http.MethodPost, "/sat/v1/chat/completions", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer sk-local")
	rec = httptest.NewRecorder()
	p.ServeV1(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("未登录应 503，实际 %d", rec.Code)
	}
}

func fileMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return st.Mode().Perm()
}

func TestWithUserCodeRewritesPath(t *testing.T) {
	cases := []struct{ in, code, want string }{
		{"https://sophnet.com/authorize.html", "ABCD-EFGH", "https://sophnet.com/sophcode/authorize.html?user_code=ABCD-EFGH"},
		{"https://sophnet.com/sophcode/authorize.html", "ABCD-EFGH", "https://sophnet.com/sophcode/authorize.html?user_code=ABCD-EFGH"},
		{"https://sophnet.com/other.html?x=1", "ABCD-EFGH", "https://sophnet.com/other.html?user_code=ABCD-EFGH&x=1"},
		{"", "ABCD-EFGH", ""},
	}
	for _, c := range cases {
		if got := withUserCode(c.in, c.code); got != c.want {
			t.Errorf("withUserCode(%q) = %q，期望 %q", c.in, got, c.want)
		}
	}
}
