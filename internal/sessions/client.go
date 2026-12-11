package sessions

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// DefaultTeamBase 团队域（增长 / 团队成员接口）。注意它与平台域 www.sophnet.com
// 是两套业务接口，但同一枚会话 JWT 在两边都认（实测）。
const DefaultTeamBase = "https://sophteam.sophnet.com"

// ProbeResult 一次探活的结论。
type ProbeResult struct {
	State       State     `json:"state"`
	HTTP        int       `json:"http"`
	Reason      string    `json:"reason,omitempty"`
	UserID      string    `json:"user_id,omitempty"`
	DisplayName string    `json:"display_name,omitempty"`
	OrgID       string    `json:"org_id,omitempty"`
	ExpiresAt   time.Time `json:"expires_at,omitzero"`
}

// APIError 团队域业务错误。保留原始 body，便于前端显示 reason（如 growth_code_not_found）。
type APIError struct {
	HTTPStatus int             `json:"http_status"`
	Status     int             `json:"status"`
	Code       string          `json:"code,omitempty"`
	Message    string          `json:"message"`
	RequestID  string          `json:"request_id,omitempty"`
	Raw        json.RawMessage `json:"raw,omitempty"`
}

func (e *APIError) Error() string {
	code := e.Code
	if code == "" {
		code = "-"
	}
	msg := fmt.Sprintf("sessions: 上游返回 %d/%s（%s）", e.HTTPStatus, code, e.Message)
	if e.RequestID != "" {
		msg += " request_id=" + e.RequestID
	}
	return msg
}

// Client 团队域客户端。只做四件事：判活、刷新、读增长档案、领取邀请奖励。
type Client struct {
	Base string
	HTTP *http.Client
}

// NewClient 构造客户端。
func NewClient(base string, hc *http.Client) *Client {
	if strings.TrimSpace(base) == "" {
		base = DefaultTeamBase
	}
	if hc == nil {
		hc = &http.Client{Timeout: 20 * time.Second}
	}
	return &Client{Base: strings.TrimRight(base, "/"), HTTP: hc}
}

// Probe 用 GET /api/user 判活。四态语义：
//
//	valid   status=ok 且 user_id 存在
//	invalid 401 / auth_required（凭据失效，可摘号）
//	blocked 403/412/429（风控，只退避，不许摘号）
//	error   网络错误、5xx、断言未命中（可能协议变了）
func (c *Client) Probe(ctx context.Context, token string) ProbeResult {
	res := ProbeResult{State: StateError}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Base+"/api/user", nil)
	if err != nil {
		res.Reason = "构造请求失败: " + err.Error()
		return res
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		res.Reason = "网络错误: " + err.Error()
		return res
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	res.HTTP = resp.StatusCode

	var doc struct {
		Status      string `json:"status"`
		Error       string `json:"error"`
		UserID      string `json:"user_id"`
		DisplayName string `json:"display_name"`
		OrgID       string `json:"org_id"`
	}
	_ = json.Unmarshal(raw, &doc)

	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		res.State = StateInvalid
		res.Reason = "会话失效（401）"
		if doc.Error != "" {
			res.Reason = "会话失效（" + doc.Error + "）"
		}
	case resp.StatusCode == http.StatusForbidden ||
		resp.StatusCode == http.StatusPreconditionFailed ||
		resp.StatusCode == http.StatusTooManyRequests:
		res.State = StateBlocked
		res.Reason = fmt.Sprintf("风控拦截（%d）", resp.StatusCode)
	case resp.StatusCode >= 500:
		res.State = StateError
		res.Reason = fmt.Sprintf("上游 %d", resp.StatusCode)
	case resp.StatusCode == http.StatusOK && doc.Status == "ok" && doc.UserID != "":
		res.State = StateValid
		res.UserID = doc.UserID
		res.DisplayName = doc.DisplayName
		res.OrgID = doc.OrgID
		res.ExpiresAt, _ = JWTExpiry(token)
	case doc.Error == "auth_required":
		res.State = StateInvalid
		res.Reason = "auth_required"
	default:
		res.State = StateError
		res.Reason = "断言未命中（协议可能已变更）"
	}
	return res
}

// Refresh 用 refresh token 换新会话。refresh token 一次性轮换，调用方必须把
// 新的 refresh 原子写回，否则下一次刷新必然失败。
func (c *Client) Refresh(ctx context.Context, refresh string) (token, next string, exp time.Time, err error) {
	if strings.TrimSpace(refresh) == "" {
		return "", "", time.Time{}, errors.New("sessions: 没有 refresh token")
	}
	body, _ := json.Marshal(map[string]string{"refreshToken": refresh})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.Base+"/api/sys/login/refresh", bytes.NewReader(body))
	if err != nil {
		return "", "", time.Time{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", "", time.Time{}, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	result, perr := parseEnvelope(raw, resp.StatusCode)
	if perr != nil {
		return "", "", time.Time{}, perr
	}
	var doc struct {
		Token          string `json:"token"`
		RefreshToken   string `json:"refreshToken"`
		Expires        string `json:"expires"`
		RefreshExpires string `json:"refreshExpires"`
	}
	if err := json.Unmarshal(result, &doc); err != nil || doc.Token == "" {
		return "", "", time.Time{}, &APIError{HTTPStatus: resp.StatusCode, Message: "刷新响应缺少 token", Raw: raw}
	}
	return doc.Token, doc.RefreshToken, parseTime(doc.Expires), nil
}

// Growth 是 /growth/me 的档案。金额单位是**元赠送金**，不是福利 token。
type Growth struct {
	Status               string          `json:"status"`
	InviteCode           string          `json:"invite_code"`
	InviteURL            string          `json:"invite_url"`
	InviterRewardYuan    float64         `json:"inviter_reward_yuan"`
	InviteeRewardYuan    float64         `json:"invitee_reward_yuan"`
	KolInviteeRewardYuan float64         `json:"kol_invitee_reward_yuan"`
	WelcomeRewardYuan    float64         `json:"welcome_reward_yuan"`
	NewUser              bool            `json:"new_user"`
	ClaimUntil           int64           `json:"claim_until"` // epoch 毫秒
	Attribution          json.RawMessage `json:"attribution"`
	Invited              struct {
		Total        int `json:"total"`
		Rewarded     int `json:"rewarded"`
		PendingPhone int `json:"pending_phone"`
	} `json:"invited"`
	RewardsYuanTotal float64           `json:"rewards_yuan_total"`
	Records          []json.RawMessage `json:"records"`
	Credit           struct {
		Status string `json:"status"`
		Limit  int    `json:"limit"`
	} `json:"credit"`
	PhoneBindURL string          `json:"phone_bind_url"`
	Raw          json.RawMessage `json:"raw,omitempty"`
}

// ClaimDeadline 领取截止时间；0 表示上游没给。
func (g *Growth) ClaimDeadline() time.Time {
	if g == nil || g.ClaimUntil <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(g.ClaimUntil)
}

// Growth 读增长档案。
func (c *Client) Growth(ctx context.Context, token string) (*Growth, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		c.Base+"/api/sophteam/v1/growth/me", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, teamError(raw, resp.StatusCode)
	}
	var g Growth
	if err := json.Unmarshal(raw, &g); err != nil {
		return nil, &APIError{HTTPStatus: resp.StatusCode, Message: "增长档案不是合法 JSON", Raw: raw}
	}
	if g.Status != "ok" {
		return nil, teamError(raw, resp.StatusCode)
	}
	g.Raw = raw
	return &g, nil
}

// Claim 用邀请码领取奖励。**不可逆**：调用前必须由人确认。
func (c *Client) Claim(ctx context.Context, token, kind, code string) (json.RawMessage, error) {
	if kind == "" {
		kind = "invite"
	}
	body, _ := json.Marshal(map[string]string{"kind": kind, "code": code})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.Base+"/api/sophteam/v1/growth/claim", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return raw, teamError(raw, resp.StatusCode)
	}
	var probe struct {
		Status string `json:"status"`
	}
	if json.Unmarshal(raw, &probe) == nil && probe.Status != "" && probe.Status != "ok" {
		return raw, teamError(raw, resp.StatusCode)
	}
	return raw, nil
}

// ClaimStrings 从领取响应里抽出可读结论（attribution.status / reason / reward_yuan）。
func ClaimStrings(raw json.RawMessage) map[string]string {
	var doc struct {
		Created     *bool `json:"created"`
		Attribution struct {
			Kind       string   `json:"kind"`
			Code       string   `json:"code"`
			Status     string   `json:"status"`
			Reason     string   `json:"reason"`
			GrantState string   `json:"grant_status"`
			RewardYuan *float64 `json:"reward_yuan"`
		} `json:"attribution"`
	}
	out := map[string]string{}
	if json.Unmarshal(raw, &doc) != nil {
		return out
	}
	if doc.Created != nil {
		if *doc.Created {
			out["created"] = "true"
		} else {
			out["created"] = "false"
		}
	}
	a := doc.Attribution
	if a.Kind != "" {
		out["kind"] = a.Kind
	}
	if a.Status != "" {
		out["status"] = a.Status
	}
	if a.Reason != "" {
		out["reason"] = a.Reason
	}
	if a.GrantState != "" {
		out["grant_status"] = a.GrantState
	}
	if a.RewardYuan != nil {
		out["reward_yuan"] = fmt.Sprintf("%g", *a.RewardYuan)
	}
	return out
}

// parseEnvelope 平台统一响应壳：status != 0 即业务失败。
func parseEnvelope(raw []byte, status int) (json.RawMessage, error) {
	var env struct {
		Status  int             `json:"status"`
		Message string          `json:"message"`
		Result  json.RawMessage `json:"result"`
		Error   *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		RequestID string `json:"request_id"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, &APIError{HTTPStatus: status, Message: "响应不是合法 JSON", Raw: raw}
	}
	if env.Status != 0 || env.Error != nil {
		e := &APIError{HTTPStatus: status, Status: env.Status, Message: env.Message,
			RequestID: env.RequestID, Raw: raw}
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

// teamError 解析团队域错误体（{status:"error", error:"auth_required"} 或
// {status:10023, error:{code,message}}）。
func teamError(raw []byte, status int) error {
	e := &APIError{HTTPStatus: status, Raw: raw}
	var env struct {
		Status    any    `json:"status"`
		Message   string `json:"message"`
		Error     any    `json:"error"`
		RequestID string `json:"request_id"`
	}
	_ = json.Unmarshal(raw, &env)
	e.Message = env.Message
	e.RequestID = env.RequestID
	switch v := env.Error.(type) {
	case string:
		e.Code = v
		if e.Message == "" {
			e.Message = v
		}
	case map[string]any:
		if c, ok := v["code"].(string); ok {
			e.Code = c
		}
		if m, ok := v["message"].(string); ok && e.Message == "" {
			e.Message = m
		}
	}
	if n, ok := env.Status.(float64); ok {
		e.Status = int(n)
	}
	if e.Message == "" {
		e.Message = fmt.Sprintf("HTTP %d", status)
	}
	return e
}

func parseTime(s string) time.Time {
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05.000-07:00"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	return time.Time{}
}
