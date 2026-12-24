// Package sat 复刻 SophCode CLI 的设备授权与运行时租约链路，
// 用纯 HTTP 换取短期推理凭证（SAT），不依赖桌面客户端。
//
// 链路（与官方 headless CLI 等价）：
//
//	POST /api/open-apis/sophcode-cli/auth/device          -> 设备码（人工授权一次）
//	POST /api/open-apis/sophcode-cli/auth/device/token    -> access/refresh token
//	POST /api/open-apis/sophcode-cli/auth/refresh         -> 轮换 token
//	POST /api/open-apis/sophcode-cli/runtime/leases       -> 租约
//	POST .../runtime/leases/{id}/qoder-token              -> SAT
//	POST {relayBase}/v1/chat/completions  Authorization: Bearer <SAT>
//
// 关键约束：refresh token 一次性轮换，本包必须是该凭证的唯一持有者，
// 不能与福利中心的 Web 会话混用（两者是不同体系的凭证）。
package sat

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultAPIBase 控制面根域。
	DefaultAPIBase = "https://www.sophnet.com"
	// DefaultRelayBase 推理中继基址（与 API 网关同一条链路）。
	DefaultRelayBase = "https://www.sophnet.com/api/open-apis"
	// DefaultClient 设备授权使用的客户端标识。
	DefaultClient = "sophcode-cli"
	// DefaultClientVersion 租约上报的客户端版本，格式与官方 CLI 一致。
	DefaultClientVersion = "sophcode-cli/1.1.5"
	// controlPrefix 控制面固定前缀。
	controlPrefix = "/api/open-apis/sophcode-cli"
)

// clockSkew 提前量：临近过期的凭证不再复用。
const clockSkew = 60 * time.Second

// Config 服务配置。
type Config struct {
	APIBase       string
	RelayBase     string
	StatePath     string
	Workspace     string
	DeviceID      string
	Client        string
	ClientVersion string
	HTTP          *http.Client
	Now           func() time.Time
	Logf          func(string, ...any)
}

// Service 负责设备授权、token 轮换、租约与 SAT 缓存。
type Service struct {
	cfg Config

	mu sync.Mutex // 只保护本地状态，保活的网络往返不能阻塞全池选号和列表
	st state

	tokenGate chan struct{} // 串行轮换一次性 refresh_token，等待者可按请求超时退出
	leaseMu   sync.Mutex    // 串行化租约获取与 SAT 签发
}

type state struct {
	AccessToken  string          `json:"access_token,omitempty"`
	RefreshToken string          `json:"refresh_token,omitempty"`
	ExpiresAt    int64           `json:"expires_at,omitempty"` // unix ms
	DeviceID     string          `json:"device_id,omitempty"`
	Lease        *leaseState     `json:"lease,omitempty"`
	Credential   *credentialStat `json:"sat,omitempty"`
	UpdatedAt    string          `json:"updated_at,omitempty"`
}

type leaseState struct {
	ID             string `json:"lease_id"`
	Epoch          int64  `json:"lease_epoch"`
	SessionID      string `json:"session_id,omitempty"`
	CredentialMode string `json:"credential_mode,omitempty"`
	ExpiresAt      int64  `json:"expires_at,omitempty"` // unix ms
}

type credentialStat struct {
	Token     string `json:"token"`
	ExpiresAt int64  `json:"expires_at"` // unix ms
}

// APIError 控制面返回的语义错误。
type APIError struct {
	Code   string
	Status int
	Desc   string
}

func (e *APIError) Error() string {
	if e.Desc != "" {
		return fmt.Sprintf("%s（%s, http %d）", e.Desc, e.Code, e.Status)
	}
	return fmt.Sprintf("%s (http %d)", e.Code, e.Status)
}

// New 构造服务；空字段用默认值补齐。
func New(cfg Config) *Service {
	if cfg.APIBase == "" {
		cfg.APIBase = DefaultAPIBase
	}
	cfg.APIBase = strings.TrimRight(cfg.APIBase, "/")
	if cfg.RelayBase == "" {
		cfg.RelayBase = DefaultRelayBase
	}
	cfg.RelayBase = strings.TrimRight(cfg.RelayBase, "/")
	if cfg.StatePath == "" {
		cfg.StatePath = "data/sat.json"
	}
	if cfg.Client == "" {
		cfg.Client = DefaultClient
	}
	if cfg.ClientVersion == "" {
		cfg.ClientVersion = DefaultClientVersion
	}
	if cfg.Workspace == "" {
		cfg.Workspace = "/"
	}
	if cfg.HTTP == nil {
		cfg.HTTP = &http.Client{Timeout: 60 * time.Second}
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	return &Service{cfg: cfg, tokenGate: make(chan struct{}, 1)}
}

// SetStatePath 分配账号文件；移出池时传空路径，禁止在途续期重新生成凭证文件。
func (s *Service) SetStatePath(path string) {
	s.mu.Lock()
	s.cfg.StatePath = path
	s.mu.Unlock()
}

// RelayBase 推理侧基址。
func (s *Service) RelayBase() string { return s.cfg.RelayBase }

// DeviceID 稳定设备标识（首次生成后落盘）。
func (s *Service) DeviceID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ensureDeviceLocked()
}

func (s *Service) ensureDeviceLocked() string {
	if s.st.DeviceID == "" {
		if s.cfg.DeviceID != "" {
			s.st.DeviceID = s.cfg.DeviceID
		} else {
			s.st.DeviceID = "sat-" + randHex(16)
		}
	}
	return s.st.DeviceID
}

// Load 读取本地状态；文件不存在视为未登录。
func (s *Service) Load() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	buf, err := os.ReadFile(s.cfg.StatePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			s.ensureDeviceLocked()
			return nil
		}
		return err
	}
	var st state
	if err := json.Unmarshal(buf, &st); err != nil {
		return fmt.Errorf("解析 %s: %w", s.cfg.StatePath, err)
	}
	s.st = st
	s.ensureDeviceLocked()
	return nil
}

// Save 原子落盘（0600）。
func (s *Service) Save() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveLocked()
}

// saveLocked 在已持有 s.mu 时落盘。
// Save() 会重新加锁，锁内调用它会死锁（sync.Mutex 不可重入）。
func (s *Service) saveLocked() error {
	if s.cfg.StatePath == "" {
		return nil
	}
	return writeState(s.cfg.StatePath, s.st)
}

func writeState(path string, st state) error {
	st.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	buf, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".sat-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(buf); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}

// DeviceStart 设备码授权起始信息。
type DeviceStart struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete,omitempty"`
	ExpiresIn               int    `json:"expires_in"`
	Interval                int    `json:"interval"`
}

// StartDevice 申请设备码；该步骤匿名可用。
func (s *Service) StartDevice(ctx context.Context) (*DeviceStart, error) {
	var out struct {
		DeviceCode              string `json:"device_code"`
		UserCode                string `json:"user_code"`
		VerificationURI         string `json:"verification_uri"`
		VerificationURIComplete string `json:"verification_uri_complete"`
		ExpiresIn               int    `json:"expires_in"`
		Interval                int    `json:"interval"`
	}
	if err := s.call(ctx, http.MethodPost, "/auth/device", map[string]any{"client": s.cfg.Client}, "", nil, &out); err != nil {
		return nil, err
	}
	if out.DeviceCode == "" {
		return nil, errors.New("设备码响应缺少 device_code")
	}
	if out.Interval <= 0 {
		out.Interval = 5
	}
	if out.ExpiresIn <= 0 {
		out.ExpiresIn = 600
	}
	uri := out.VerificationURIComplete
	if uri == "" {
		uri = out.VerificationURI
	}
	uri = withUserCode(uri, out.UserCode)
	return &DeviceStart{
		DeviceCode:              out.DeviceCode,
		UserCode:                out.UserCode,
		VerificationURI:         out.VerificationURI,
		VerificationURIComplete: uri,
		ExpiresIn:               out.ExpiresIn,
		Interval:                out.Interval,
	}, nil
}

// PollDevice 兑换一次设备码。未授权时返回 code=authorization_pending。
func (s *Service) PollDevice(ctx context.Context, deviceCode string) error {
	if strings.TrimSpace(deviceCode) == "" {
		return errors.New("device_code 不能为空")
	}
	var out struct {
		AccessToken    string          `json:"access_token"`
		RefreshToken   string          `json:"refresh_token"`
		ExpiresIn      json.RawMessage `json:"expires_in"`
		SophnetSession json.RawMessage `json:"sophnet_session"`
	}
	if err := s.call(ctx, http.MethodPost, "/auth/device/token", map[string]any{"deviceCode": deviceCode}, "", nil, &out); err != nil {
		return err
	}
	if out.AccessToken == "" || out.RefreshToken == "" {
		return errors.New("设备授权响应缺少 access_token / refresh_token")
	}
	s.mu.Lock()
	s.st.AccessToken = out.AccessToken
	s.st.RefreshToken = out.RefreshToken
	s.st.ExpiresAt = s.nowMs() + secondsToMs(flexSeconds(out.ExpiresIn))
	// 设备码换来的 token 与既有租约不配套，一律作废。
	s.st.Lease = nil
	s.st.Credential = nil
	s.ensureDeviceLocked()
	s.mu.Unlock()
	return s.Save()
}

// ImportDeviceTokens 用外部（如 onboarding）刚换到的设备授权凭证接管控制面登录。
//
// 仅替换 access / refresh 并作废旧租约与 SAT 缓存；refresh token 是单点持有的，
// 调用后旧值作废，必须由本服务落盘独占。expires 为零时按 1 小时兜底。
func (s *Service) ImportDeviceTokens(access, refresh string, expires time.Time) error {
	access = strings.TrimSpace(access)
	refresh = strings.TrimSpace(refresh)
	if access == "" || refresh == "" {
		return errors.New("sat: access / refresh token 不能为空")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.st.AccessToken = access
	s.st.RefreshToken = refresh
	if expires.IsZero() {
		expires = time.Now().Add(time.Hour)
	}
	s.st.ExpiresAt = expires.UnixMilli()
	s.st.Lease = nil
	s.st.Credential = nil
	s.ensureDeviceLocked()
	return s.saveLocked()
}

// LoggedIn 是否持有可用于控制面的 token。
func (s *Service) LoggedIn() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.st.RefreshToken != ""
}

// Refresh 强制轮换 access token。refresh token 一次性，必须串行。
func (s *Service) Refresh(ctx context.Context) error {
	_, err := s.token(ctx, true)
	return err
}

func (s *Service) accessToken(ctx context.Context) (string, error) {
	return s.token(ctx, false)
}

func (s *Service) token(ctx context.Context, force bool) (string, error) {
	select {
	case s.tokenGate <- struct{}{}:
		defer func() { <-s.tokenGate }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	s.mu.Lock()
	access, refresh, expires := s.st.AccessToken, s.st.RefreshToken, s.st.ExpiresAt
	s.mu.Unlock()
	if !force && access != "" && expires-s.nowMs() > int64(clockSkew/time.Millisecond) {
		return access, nil
	}
	if refresh == "" {
		return "", &APIError{Code: "unauthenticated", Status: http.StatusUnauthorized, Desc: "尚未完成设备授权"}
	}
	var out struct {
		AccessToken  string          `json:"access_token"`
		RefreshToken string          `json:"refresh_token"`
		ExpiresIn    json.RawMessage `json:"expires_in"`
	}
	if err := s.call(ctx, http.MethodPost, "/auth/refresh", map[string]any{"refreshToken": refresh}, "", nil, &out); err != nil {
		return "", err
	}
	if out.AccessToken == "" || out.RefreshToken == "" {
		return "", errors.New("刷新响应缺少 access_token / refresh_token")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// 续期期间可能重新授权，旧响应不能覆盖新凭证。
	if s.st.RefreshToken != refresh {
		return "", errors.New("续期期间设备凭证已更换")
	}
	s.st.AccessToken = out.AccessToken
	s.st.RefreshToken = out.RefreshToken
	s.st.ExpiresAt = s.nowMs() + secondsToMs(flexSeconds(out.ExpiresIn))
	s.ensureDeviceLocked()
	// refresh_token 一次性轮换：服务端在返回新 token 的同时作废旧值。
	// 必须立刻落盘，否则进程重启后磁盘上仍是已作废的旧 token，
	// 表现为「重新授权后一切正常，一重启就要再授权一次」。
	// 落盘失败不阻断本次调用：内存里的新凭证仍然有效，代价是重启会丢。
	if err := s.saveLocked(); err != nil {
		s.cfg.Logf("[sat] 刷新后落盘失败: %v", err)
	}
	return s.st.AccessToken, nil
}

// EnsureLease 获取（或复用）运行租约。
func (s *Service) EnsureLease(ctx context.Context) (*leaseState, error) {
	s.leaseMu.Lock()
	defer s.leaseMu.Unlock()
	return s.ensureLeaseLocked(ctx, false)
}

func (s *Service) ensureLeaseLocked(ctx context.Context, force bool) (*leaseState, error) {
	s.mu.Lock()
	cur := s.st.Lease
	s.mu.Unlock()
	now := s.nowMs()
	if !force && cur != nil && cur.ID != "" && (cur.ExpiresAt == 0 || cur.ExpiresAt-now > int64(clockSkew/time.Millisecond)) {
		return cur, nil
	}

	token, err := s.accessToken(ctx)
	if err != nil {
		return nil, err
	}
	payload := map[string]any{
		"deviceId":                 s.DeviceID(),
		"instanceId":               "headless-" + randHex(8),
		"protocolVersion":          2,
		"sessionId":                "headless-" + randHex(8),
		"workspaceHash":            workspaceHash(s.cfg.Workspace),
		"clientVersion":            s.cfg.ClientVersion,
		"clientType":               "cli",
		"supportedCredentialModes": []string{"SERVICE_ACCOUNT_CALLBACK"},
	}
	var out struct {
		LeaseID        string          `json:"leaseId"`
		LeaseEpoch     json.RawMessage `json:"leaseEpoch"`
		SessionID      string          `json:"sessionId"`
		CredentialMode string          `json:"credentialMode"`
		ExpiresAt      json.RawMessage `json:"expiresAt"`
	}
	if err := s.call(ctx, http.MethodPost, "/runtime/leases", payload, token, nil, &out); err != nil {
		return nil, err
	}
	if out.LeaseID == "" {
		return nil, errors.New("租约响应缺少 leaseId")
	}
	if out.CredentialMode != "" && out.CredentialMode != "SERVICE_ACCOUNT_CALLBACK" {
		return nil, fmt.Errorf("租约凭证模式不受支持: %s", out.CredentialMode)
	}
	lease := &leaseState{
		ID:             out.LeaseID,
		Epoch:          flexInt(out.LeaseEpoch),
		SessionID:      out.SessionID,
		CredentialMode: out.CredentialMode,
		ExpiresAt:      flexTimeMs(out.ExpiresAt),
	}
	s.mu.Lock()
	s.st.Lease = lease
	s.st.Credential = nil // 新租约必须换新 SAT
	s.mu.Unlock()
	if err := s.Save(); err != nil {
		s.cfg.Logf("[sat] 落盘失败: %v", err)
	}
	return lease, nil
}

// SAT 返回可用的短期推理凭证；过期前会复用缓存。
func (s *Service) SAT(ctx context.Context) (string, error) {
	return s.sat(ctx, false)
}

func (s *Service) sat(ctx context.Context, force bool) (string, error) {
	s.leaseMu.Lock()
	defer s.leaseMu.Unlock()

	now := s.nowMs()
	s.mu.Lock()
	if !force && s.st.Credential != nil && s.st.Credential.Token != "" &&
		s.st.Credential.ExpiresAt-now > int64(clockSkew/time.Millisecond) {
		tok := s.st.Credential.Token
		s.mu.Unlock()
		return tok, nil
	}
	s.mu.Unlock()

	lease, err := s.ensureLeaseLocked(ctx, force)
	if err != nil {
		return "", err
	}
	token, err := s.accessToken(ctx)
	if err != nil {
		return "", err
	}
	var out struct {
		Token     string          `json:"token"`
		ExpiresAt json.RawMessage `json:"expiresAt"`
	}
	hdr := map[string]string{"X-SophCode-Lease-Epoch": strconv.FormatInt(lease.Epoch, 10)}
	path := "/runtime/leases/" + urlPathEscape(lease.ID) + "/qoder-token"
	if err := s.call(ctx, http.MethodPost, path, nil, token, hdr, &out); err != nil {
		return "", err
	}
	if out.Token == "" {
		return "", errors.New("SAT 响应缺少 token")
	}
	exp := flexTimeMs(out.ExpiresAt)
	if exp == 0 {
		exp = now + int64(5*time.Minute/time.Millisecond)
	}
	s.mu.Lock()
	s.st.Credential = &credentialStat{Token: out.Token, ExpiresAt: exp}
	s.mu.Unlock()
	if err := s.Save(); err != nil {
		s.cfg.Logf("[sat] 落盘失败: %v", err)
	}
	return out.Token, nil
}

// InvalidateSAT 丢弃缓存（上游 401 时调用）；下次调用重新签发。
func (s *Service) InvalidateSAT() {
	s.mu.Lock()
	s.st.Credential = nil
	s.mu.Unlock()
}

// Release 释放租约；失败不致命。
func (s *Service) Release(ctx context.Context) error {
	s.leaseMu.Lock()
	defer s.leaseMu.Unlock()
	s.mu.Lock()
	lease := s.st.Lease
	s.mu.Unlock()
	if lease == nil || lease.ID == "" {
		return nil
	}
	token, err := s.accessToken(ctx)
	if err != nil {
		return err
	}
	hdr := map[string]string{"X-SophCode-Lease-Epoch": strconv.FormatInt(lease.Epoch, 10)}
	path := "/runtime/leases/" + urlPathEscape(lease.ID) + "/release"
	callErr := s.call(ctx, http.MethodPost, path, map[string]any{}, token, hdr, nil)
	s.mu.Lock()
	s.st.Lease = nil
	s.st.Credential = nil
	s.mu.Unlock()
	if err := s.Save(); err != nil {
		s.cfg.Logf("[sat] 落盘失败: %v", err)
	}
	return callErr
}

// UserID 从当前 code access_token 的 JWT payload 里取 userId（不验签，仅用于展示/匹配账号）。
func (s *Service) UserID() string {
	s.mu.Lock()
	tok := s.st.AccessToken
	s.mu.Unlock()
	parts := strings.Split(tok, ".")
	if len(parts) < 2 {
		return ""
	}
	seg := parts[1]
	if m := len(seg) % 4; m != 0 {
		seg += strings.Repeat("=", 4-m)
	}
	raw, err := base64.URLEncoding.DecodeString(seg)
	if err != nil {
		if raw, err = base64.RawURLEncoding.DecodeString(parts[1]); err != nil {
			return ""
		}
	}
	var claims struct {
		UserID json.Number `json:"userId"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if dec.Decode(&claims) != nil {
		return ""
	}
	return strings.TrimSpace(claims.UserID.String())
}

// Usage 查询当前 code 凭证的配额用量（GET /me → usage{dailyUsed,dailyLimit,monthlyUsed,monthlyLimit}）。
// 给 Code 池面板展示「今日/本月已用」用；只读、不发额度。
func (s *Service) Usage(ctx context.Context) (map[string]any, error) {
	token, err := s.accessToken(ctx)
	if err != nil {
		return nil, err
	}
	var out struct {
		Usage map[string]any `json:"usage"`
	}
	if err := s.call(ctx, http.MethodGet, "/me", nil, token, nil, &out); err != nil {
		return nil, err
	}
	if out.Usage == nil {
		out.Usage = map[string]any{}
	}
	return out.Usage, nil
}

// Status 脱敏状态，供管理面展示。
func (s *Service) Status() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.nowMs()
	out := map[string]any{
		"logged_in":      s.st.RefreshToken != "",
		"device_id":      s.st.DeviceID,
		"api_base":       s.cfg.APIBase,
		"relay_base":     s.cfg.RelayBase,
		"client_version": s.cfg.ClientVersion,
		"now":            time.UnixMilli(now).UTC().Format(time.RFC3339),
	}
	if s.st.AccessToken != "" {
		out["access_token_expires_at"] = time.UnixMilli(s.st.ExpiresAt).UTC().Format(time.RFC3339)
		out["access_token_expired"] = s.st.ExpiresAt <= now
	}
	if s.st.Lease != nil {
		out["lease"] = map[string]any{
			"lease_id":        s.st.Lease.ID,
			"lease_epoch":     s.st.Lease.Epoch,
			"session_id":      s.st.Lease.SessionID,
			"credential_mode": s.st.Lease.CredentialMode,
			"expires_at":      msToRFC3339(s.st.Lease.ExpiresAt),
		}
	}
	if s.st.Credential != nil {
		out["sat"] = map[string]any{
			"expires_at": msToRFC3339(s.st.Credential.ExpiresAt),
			"expired":    s.st.Credential.ExpiresAt <= now,
			"masked":     mask(s.st.Credential.Token),
		}
	}
	return out
}

// call 统一控制面请求：解析 {result:...} 包装与 {error,error_description} 错误体。
func (s *Service) call(ctx context.Context, method, path string, body any, bearer string, headers map[string]string, out any) error {
	var rd io.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(buf)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.cfg.APIBase+controlPrefix+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", s.cfg.ClientVersion)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := s.cfg.HTTP.Do(req)
	if err != nil {
		return &APIError{Code: "network", Status: http.StatusBadGateway, Desc: err.Error()}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return decodeError(resp.StatusCode, raw)
	}
	if out == nil || len(raw) == 0 {
		return nil
	}
	var envelope struct {
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(raw, &envelope); err == nil && len(envelope.Result) > 0 && string(envelope.Result) != "null" {
		raw = envelope.Result
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("解析响应失败: %w", err)
	}
	return nil
}

func decodeError(status int, raw []byte) error {
	var body struct {
		Error     string `json:"error"`
		ErrorDesc string `json:"error_description"`
		Message   string `json:"message"`
		Code      string `json:"code"`
	}
	_ = json.Unmarshal(raw, &body)
	code := body.Error
	if code == "" {
		code = body.Code
	}
	if code == "" {
		code = fmt.Sprintf("http_%d", status)
	}
	desc := body.ErrorDesc
	if desc == "" {
		desc = body.Message
	}
	if code == "http_401" && body.Error == "" {
		code = "unauthenticated"
	}
	return &APIError{Code: code, Status: status, Desc: desc}
}

// IsPending 判断是否仍在等待用户在浏览器里授权。
func IsPending(err error) bool {
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.Code == "authorization_pending" || ae.Code == "slow_down"
	}
	return false
}

// ── 小工具 ──────────────────────────────────────────────────────────────

func workspaceHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func randHex(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(buf)
}

func mask(tok string) string {
	if len(tok) <= 12 {
		return "***"
	}
	return tok[:6] + "***" + tok[len(tok)-4:]
}

func (s *Service) nowMs() int64 {
	return s.cfg.Now().UnixMilli()
}

func secondsToMs(sec int64) int64 { return sec * 1000 }

// flexSeconds 兼容 expires_in 为数字或字符串。
func flexSeconds(raw json.RawMessage) int64 {
	return flexInt(raw)
}

// flexInt 兼容数字、浮点与字符串。
func flexInt(raw json.RawMessage) int64 {
	if len(raw) == 0 {
		return 0
	}
	var num json.Number
	if err := json.Unmarshal(raw, &num); err == nil {
		if i, err := num.Int64(); err == nil {
			return i
		}
		if f, err := num.Float64(); err == nil {
			return int64(f)
		}
	}
	var str string
	if err := json.Unmarshal(raw, &str); err == nil {
		if i, err := strconv.ParseInt(strings.TrimSpace(str), 10, 64); err == nil {
			return i
		}
	}
	return 0
}

// flexTimeMs 兼容 unix 秒 / unix 毫秒 / RFC3339 字符串，统一返回毫秒。
func flexTimeMs(raw json.RawMessage) int64 {
	if len(raw) == 0 {
		return 0
	}
	var str string
	if err := json.Unmarshal(raw, &str); err == nil && str != "" {
		if t, err := time.Parse(time.RFC3339Nano, str); err == nil {
			return t.UnixMilli()
		}
	}
	n := flexInt(raw)
	switch {
	case n <= 0:
		return 0
	case n < 1e11: // 秒
		return n * 1000
	default: // 毫秒
		return n
	}
}

func msToRFC3339(ms int64) string {
	if ms == 0 {
		return ""
	}
	return time.UnixMilli(ms).UTC().Format(time.RFC3339)
}

// urlPathEscape 只转义路径段中的保留字符，避免把 leaseId 的特殊字符带进 URL。
func urlPathEscape(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.', r == '~':
			b.WriteRune(r)
		default:
			b.WriteString(fmt.Sprintf("%%%02X", r))
		}
	}
	return b.String()
}

// withUserCode 把设备码拼进授权页。
//
// 官方 CLI 会把 /authorize.html 改写成 /sophcode/authorize.html 再挂 user_code；
// 直接访问旧路径只会落到 SPA 兜底页（标题不是「Codingplan 授权」）。
func withUserCode(raw, code string) string {
	if raw == "" {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	if u.Path == "/authorize.html" {
		u.Path = "/sophcode/authorize.html"
	}
	if code != "" {
		q := u.Query()
		q.Set("user_code", code)
		u.RawQuery = q.Encode()
	}
	return u.String()
}

// SATExpiring 返回凭证与其到期时间（unix 毫秒），供需要协商有效期的调用方使用
// （例如 SophCode 引擎的 host 回调协议要求 expires_at）。
func (s *Service) SATExpiring(ctx context.Context) (string, int64, error) {
	tok, err := s.sat(ctx, false)
	if err != nil {
		return "", 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.st.Credential != nil {
		return tok, s.st.Credential.ExpiresAt, nil
	}
	return tok, 0, nil
}
