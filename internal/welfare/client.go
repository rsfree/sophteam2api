// Package welfare 封装 SophNet 福利中心（签到 / 每日任务 / 邀请）的会话态接口。
//
// 与 internal/proxy 的边界：proxy 用 stkp- 密钥调推理网关 /api/open-apis/v1/*，
// welfare 用 Web 会话 JWT 调业务接口 /api/sys/*。两套凭证不可互换——会话 token
// 调推理会得到 401「授权信息不正确」，反之 stkp- 密钥调 /api/sys/* 同样不认。
package welfare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// DefaultBase 平台主域。注意 open-apis 走 www，业务接口裸域亦可用，统一用 www。
const DefaultBase = "https://www.sophnet.com"

// ErrNoSession 未配置会话 token。
var ErrNoSession = errors.New("welfare: 未配置会话 token")

// APIError 上游业务错误。status 非 0 或 HTTP 非 2xx 均归一到这里，
// RequestID 原样保留，便于对账。
type APIError struct {
	HTTPStatus int    `json:"http_status"`
	Status     int    `json:"status"`
	Code       string `json:"code"`
	Message    string `json:"message"`
	RequestID  string `json:"request_id"`
}

func (e *APIError) Error() string {
	code := e.Code
	if code == "" {
		code = "-"
	}
	msg := fmt.Sprintf("welfare: 上游返回 %d/%s（%s）", e.HTTPStatus, code, e.Message)
	if e.RequestID != "" {
		msg += " request_id=" + e.RequestID
	}
	return msg
}

// AuthRelated 判断是否属于「需要刷新会话」的错误。
func (e *APIError) AuthRelated() bool {
	if e.HTTPStatus == http.StatusUnauthorized {
		return true
	}
	switch e.Code {
	case "REFRESH_TOKEN_EXPIRED", "TOKEN_EXPIRED", "USER_LOGIN_REQUIRED", "AUTH_REQUIRED":
		return true
	}
	return e.Status == 10023
}

// Business 判断是否为指定业务错误码。
func (e *APIError) Business(code string) bool { return e.Code == code }

// HTTPError 网络层失败。
type HTTPError struct {
	Op  string
	Err error
}

func (e *HTTPError) Error() string { return "welfare: " + e.Op + " 失败: " + e.Err.Error() }
func (e *HTTPError) Unwrap() error { return e.Err }

// Client 会话态 API 客户端，可安全并发使用。
type Client struct {
	Base string
	HTTP *http.Client

	// OnRotate 在 token 刷新成功后回调，供上层落盘（refresh token 是一次性轮换的）。
	OnRotate func(access, refresh string, expires time.Time)

	mu      sync.Mutex
	access  string
	refresh string
	expires time.Time

	refreshMu sync.Mutex // 串行化刷新，避免并发轮换
}

// NewClient 构造客户端。
func NewClient(base string, hc *http.Client) *Client {
	if strings.TrimSpace(base) == "" {
		base = DefaultBase
	}
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	return &Client{Base: strings.TrimRight(base, "/"), HTTP: hc}
}

// SetTokens 更新会话凭证（空 refresh 表示不覆盖已有 refresh token）。
func (c *Client) SetTokens(access, refresh string, expires time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.access = strings.TrimSpace(access)
	if strings.TrimSpace(refresh) != "" {
		c.refresh = strings.TrimSpace(refresh)
	}
	c.expires = expires
}

// Tokens 返回当前凭证快照（仅内部与落盘使用，禁止直接吐给前端）。
func (c *Client) Tokens() (access, refresh string, expires time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.access, c.refresh, c.expires
}

// HasSession 是否已有可用会话凭证。
func (c *Client) HasSession() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.access != "" || c.refresh != ""
}

// envelope 上游统一响应壳。
type envelope struct {
	Status    int             `json:"status"`
	Message   string          `json:"message"`
	Result    json.RawMessage `json:"result"`
	Error     *envelopeError  `json:"error"`
	RequestID string          `json:"request_id"`
}

type envelopeError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// GetRaw 供同进程其他组件复用本客户端的会话凭证访问平台只读接口。
//
// 存在的理由：refresh token 是**一次性轮换**的，若余额/用量模块各自持有
// 一份凭证并独立续期，两边会互相把对方的 token 作废。故全会话凭证只在
// 本包维护，其他模块通过本方法借道，不重复实现认证。
func (c *Client) GetRaw(ctx context.Context, path string, q url.Values) (json.RawMessage, error) {
	return c.call(ctx, http.MethodGet, path, q, nil)
}

// call 发起请求；401 时刷新一次再重试。
func (c *Client) call(ctx context.Context, method, path string, q url.Values, body any) (json.RawMessage, error) {
	accessBefore, _, _ := c.Tokens()
	raw, status, err := c.attempt(ctx, method, path, q, body)
	if err != nil {
		return nil, err
	}
	if status == http.StatusUnauthorized {
		// 并发场景下可能已有别的请求完成刷新：此时直接用新 token 重试，不重复轮换。
		if cur, _, _ := c.Tokens(); cur == accessBefore {
			if rerr := c.refreshSession(ctx); rerr != nil {
				// 刷新失败时把原始 401 语义抛出去（通常是 refresh token 也过期了）
				if _, perr := parseEnvelope(raw, status); perr != nil {
					return nil, perr
				}
				return nil, rerr
			}
		}
		raw, status, err = c.attempt(ctx, method, path, q, body)
		if err != nil {
			return nil, err
		}
	}
	return parseEnvelope(raw, status)
}

func (c *Client) attempt(ctx context.Context, method, path string, q url.Values, body any) ([]byte, int, error) {
	c.mu.Lock()
	access := c.access
	c.mu.Unlock()
	if access == "" {
		return nil, 0, ErrNoSession
	}

	u := c.Base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	var rdr io.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			return nil, 0, &HTTPError{Op: "编码请求体", Err: err}
		}
		rdr = bytes.NewReader(buf)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rdr)
	if err != nil {
		return nil, 0, &HTTPError{Op: "构造请求", Err: err}
	}
	req.Header.Set("Authorization", "Bearer "+access)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, 0, &HTTPError{Op: method + " " + path, Err: err}
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, resp.StatusCode, &HTTPError{Op: "读取响应", Err: err}
	}
	return payload, resp.StatusCode, nil
}

func parseEnvelope(raw []byte, status int) (json.RawMessage, error) {
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, &APIError{HTTPStatus: status, Message: "响应不是合法 JSON: " + truncate(string(raw), 200)}
	}
	if env.Status != 0 || env.Error != nil {
		e := &APIError{
			HTTPStatus: status,
			Status:     env.Status,
			Message:    env.Message,
			RequestID:  env.RequestID,
		}
		if env.Error != nil {
			e.Code = env.Error.Code
			if e.Message == "" {
				e.Message = env.Error.Message
			}
		}
		return nil, e
	}
	return env.Result, nil
}

// refreshSession 用 refresh token 换新会话；并发下只允许一个刷新在途，
// 后到者发现 token 已被换掉就直接复用，避免重复轮换导致 refresh token 失效。
func (c *Client) refreshSession(ctx context.Context) error {
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()

	c.mu.Lock()
	refresh := c.refresh
	c.mu.Unlock()
	if refresh == "" {
		return ErrNoSession
	}

	body, _ := json.Marshal(map[string]string{"refreshToken": refresh})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.Base+"/api/sys/login/refresh", bytes.NewReader(body))
	if err != nil {
		return &HTTPError{Op: "构造刷新请求", Err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return &HTTPError{Op: "刷新会话", Err: err}
	}
	defer resp.Body.Close()
	payload, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	result, perr := parseEnvelope(payload, resp.StatusCode)
	if perr != nil {
		return perr
	}

	var doc struct {
		Token          string `json:"token"`
		RefreshToken   string `json:"refreshToken"`
		Expires        string `json:"expires"`
		RefreshExpires string `json:"refreshExpires"`
	}
	if err := json.Unmarshal(result, &doc); err != nil || doc.Token == "" {
		return &APIError{HTTPStatus: resp.StatusCode, Message: "刷新响应缺少 token"}
	}

	exp := parseTime(doc.Expires)
	c.mu.Lock()
	c.access = doc.Token
	if doc.RefreshToken != "" {
		c.refresh = doc.RefreshToken
	}
	c.expires = exp
	refreshOut := c.refresh
	accessOut := c.access
	c.mu.Unlock()

	if c.OnRotate != nil {
		c.OnRotate(accessOut, refreshOut, exp)
	}
	return nil
}

func parseTime(s string) time.Time {
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05.000-07:00"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
