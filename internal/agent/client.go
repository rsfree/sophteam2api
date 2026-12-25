// Package agent 是 SophTeam Agent（sophteam.sophnet.com · digital-employee）的
// 会话客户端与多账号 Agent 池：把「向 Agent 发消息 → 等待回复」封装成同步
// ChatCompletion，让 /agent/v1 前门可以用它当上游。
//
// 计费口径：SophTeam Agent 的对话消耗账户余额里的「赠送 + 信控额度」
// （creditLimitScope=SOPHTEAM，新用户 ¥100 信控），与 Code 通道
// （SOPHTEAM_CODE / SAT，租约只看赠送+充值）是两套账——这也是那 ¥100
// 信控唯一能花出去的入口。
//
// 对话协议（实测 sophteam.sophnet.com，2026-12-25）：
//
//	GET  /api/digital-employee/models?scope=cloud               模型目录
//	GET  /api/digital-employee/home/directory                   成员（含 Agent）
//	GET  /api/digital-employee/agents/{agent_id}                Agent 详情（model / config_version / channels）
//	PATCH /api/digital-employee/servers/{srv}/agents/{id}/profile  切模型 {default_model, version}
//	POST /api/digital-employee/messages/send                    发消息 {ch_id, text, muid} → turn.id=run_id
//	GET  /api/sophteam/v1/runs/{run_id}                         运行状态（done 后 output.message_id）
//	GET  /api/digital-employee/channels/{ch_id}/messages?limit=  频道消息（升序，最新 N 条）
package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultTeamBase 是团队域（Agent 会话、模型目录、运行状态）。
	DefaultTeamBase = "https://sophteam.sophnet.com"
	// DefaultPlatformBase 是平台域（Web 会话刷新 /api/sys/login/refresh）。
	DefaultPlatformBase = "https://www.sophnet.com"
	// DefaultServerID 是团队域的默认 server（/api/digital-employee/servers 的 server_id）。
	DefaultServerID = "srv_sophteam"

	userAgent = "sophteam2api/agent"
	// tokenRefreshSkew 提前多久刷新 access token（会话 JWT 约 2 小时有效）。
	tokenRefreshSkew = 3 * time.Minute
	defaultHTTPTime  = 30 * time.Second
)

// Config 是客户端 / 池配置（零值即生产默认）。
type Config struct {
	TeamBase     string       // 默认 https://sophteam.sophnet.com
	PlatformBase string       // 默认 https://www.sophnet.com（refresh）
	HTTP         *http.Client // nil = 30s 超时
	Logf         func(string, ...any)
}

func (c Config) normalized() Config {
	if strings.TrimSpace(c.TeamBase) == "" {
		c.TeamBase = DefaultTeamBase
	}
	if strings.TrimSpace(c.PlatformBase) == "" {
		c.PlatformBase = DefaultPlatformBase
	}
	c.TeamBase = strings.TrimRight(strings.TrimSpace(c.TeamBase), "/")
	c.PlatformBase = strings.TrimRight(strings.TrimSpace(c.PlatformBase), "/")
	if c.HTTP == nil {
		c.HTTP = &http.Client{Timeout: defaultHTTPTime}
	}
	if c.Logf == nil {
		c.Logf = func(string, ...any) {}
	}
	return c
}

// Token 是一份官网 Web 会话（authorized-token cookie 里的 accessToken / refreshToken）。
// 注意 refreshToken 一次性轮换：刷新成功后必须立刻保存新值，旧值随即失效。
type Token struct {
	Access  string    `json:"access_token"`
	Refresh string    `json:"refresh_token,omitempty"`
	Expires time.Time `json:"expires_at,omitempty"`
}

// Error 是上游 / 鉴权错误（HTTP 状态 + 业务 code）。
type Error struct {
	Status  int
	Code    string
	Message string
}

func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	if e.Code != "" {
		return fmt.Sprintf("agent: %s (http %d)", e.Code, e.Status)
	}
	return fmt.Sprintf("agent: http %d", e.Status)
}

// Client 是一个账号（Web 会话）的 SophTeam Agent HTTP 客户端。
type Client struct {
	cfg Config

	mu        sync.Mutex
	access    string
	refresh   string
	expires   time.Time
	onRefresh func(Token)
}

// NewClient 构造客户端。onRefresh 在每次 token 刷新后回调（用于把轮换后的
// refreshToken 立刻落盘）；可为 nil。
func NewClient(cfg Config, tok Token, onRefresh func(Token)) *Client {
	return &Client{
		cfg:       cfg.normalized(),
		access:    tok.Access,
		refresh:   tok.Refresh,
		expires:   tok.Expires,
		onRefresh: onRefresh,
	}
}

// Tokens 返回当前 token 快照。
func (c *Client) Tokens() Token {
	c.mu.Lock()
	defer c.mu.Unlock()
	return Token{Access: c.access, Refresh: c.refresh, Expires: c.expires}
}

// accessToken 返回可用 access token；临近过期或 force 时用 refreshToken 换新。
// 刷新在锁内串行进行：refreshToken 一次性轮换，并发刷新会互相作废。
func (c *Client) accessToken(ctx context.Context, force bool) (string, error) {
	c.mu.Lock()
	need := force || c.access == "" || (!c.expires.IsZero() && time.Until(c.expires) <= tokenRefreshSkew)
	if !need {
		tok := c.access
		c.mu.Unlock()
		return tok, nil
	}
	err := c.refreshLocked(ctx)
	tok := Token{Access: c.access, Refresh: c.refresh, Expires: c.expires}
	c.mu.Unlock()
	if err != nil {
		return "", err
	}
	if c.onRefresh != nil {
		c.onRefresh(tok)
	}
	return tok.Access, nil
}

// refreshLocked 调平台域 /api/sys/login/refresh（调用方需持有 c.mu）。
func (c *Client) refreshLocked(ctx context.Context) error {
	if c.refresh == "" {
		return &Error{Status: http.StatusUnauthorized, Code: "unauthorized", Message: "no refresh token"}
	}
	body, _ := json.Marshal(map[string]string{"refreshToken": c.refresh})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.PlatformBase+"/api/sys/login/refresh", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent)
	resp, err := c.cfg.HTTP.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &Error{Status: 0, Code: "network", Message: err.Error()}
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return parseError(resp.StatusCode, raw)
	}
	var env struct {
		Status int `json:"status"`
		Result struct {
			Token          string `json:"token"`
			AccessToken    string `json:"accessToken"`
			Expires        string `json:"expires"`
			RefreshToken   string `json:"refreshToken"`
			RefreshExpires string `json:"refreshExpires"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return &Error{Status: resp.StatusCode, Code: "bad_response", Message: "refresh response is not JSON"}
	}
	nt := strings.TrimSpace(env.Result.Token)
	if nt == "" {
		nt = strings.TrimSpace(env.Result.AccessToken)
	}
	if nt == "" {
		return &Error{Status: http.StatusUnauthorized, Code: "unauthorized", Message: "refresh returned no token"}
	}
	c.access = nt
	if rt := strings.TrimSpace(env.Result.RefreshToken); rt != "" {
		c.refresh = rt
	}
	if t, err := time.Parse(time.RFC3339Nano, env.Result.Expires); err == nil {
		c.expires = t
	} else {
		c.expires = time.Now().Add(90 * time.Minute)
	}
	return nil
}

// parseError 把上游错误响应解析成 *Error（团队域是 {"status":"error","error":"code","message":...}）。
func parseError(status int, raw []byte) *Error {
	e := &Error{Status: status}
	var j struct {
		Error   any    `json:"error"`
		Code    any    `json:"code"`
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &j) == nil {
		switch v := j.Error.(type) {
		case string:
			e.Code = v
		case map[string]any:
			if s, ok := v["code"].(string); ok {
				e.Code = s
			}
		}
		if e.Code == "" {
			if s, ok := j.Code.(string); ok {
				e.Code = s
			}
		}
		e.Message = strings.TrimSpace(j.Message)
	}
	if e.Code == "" {
		e.Code = "http_" + strconv.Itoa(status)
	}
	if e.Message == "" {
		e.Message = http.StatusText(status)
	}
	return e
}

// doJSON 发一次带会话凭据的请求；401 时强制刷新 token 重试一次。
func (c *Client) doJSON(ctx context.Context, method, path string, body any, out any) error {
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return err
		}
	}
	for attempt := 0; attempt < 2; attempt++ {
		tok, err := c.accessToken(ctx, attempt > 0)
		if err != nil {
			return err
		}
		var rdr io.Reader
		if payload != nil {
			rdr = bytes.NewReader(payload)
		}
		req, err := http.NewRequestWithContext(ctx, method, c.cfg.TeamBase+path, rdr)
		if err != nil {
			return err
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", userAgent)
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := c.cfg.HTTP.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return &Error{Status: 0, Code: "network", Message: err.Error()}
		}
		raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()
		if rerr != nil {
			return &Error{Status: resp.StatusCode, Code: "read", Message: rerr.Error()}
		}
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return parseError(resp.StatusCode, raw)
		}
		if out != nil {
			if err := json.Unmarshal(raw, out); err != nil {
				return &Error{Status: resp.StatusCode, Code: "bad_response", Message: "response is not JSON"}
			}
		}
		return nil
	}
	return &Error{Status: http.StatusUnauthorized, Code: "unauthorized", Message: "unauthorized after refresh"}
}

// Model 是 /api/digital-employee/models 返回的一个可选模型。
type Model struct {
	ID          string  `json:"id"`
	DisplayName string  `json:"display_name"`
	Label       string  `json:"label"`
	Kind        string  `json:"kind"`
	Available   bool    `json:"available"`
	PriceFactor float64 `json:"price_factor"`
	ImageInput  bool    `json:"image_input"`
}

type modelsEnvelope struct {
	Status         string  `json:"status"`
	Available      bool    `json:"available"`
	Items          []Model `json:"items"`
	Models         []Model `json:"models"`
	CatalogueScope string  `json:"catalogue_scope"`
}

// Models 拉取 Agent 的云端模型目录（GET /api/digital-employee/models?scope=cloud）。
func (c *Client) Models(ctx context.Context) ([]Model, error) {
	var env modelsEnvelope
	if err := c.doJSON(ctx, http.MethodGet, "/api/digital-employee/models?scope=cloud", nil, &env); err != nil {
		return nil, err
	}
	items := env.Items
	if len(items) == 0 {
		items = env.Models
	}
	return items, nil
}

// DirectoryItem 是 /api/digital-employee/home/directory 的成员条目。
type DirectoryItem struct {
	MemberKind  string `json:"member_kind"` // agent | human
	MemberID    string `json:"member_id"`
	DisplayName string `json:"display_name"`
	AgentStatus string `json:"agent_status"`
}

// Directory 列出账号所在团队域的成员（用于发现属于该账号的 Agent）。
func (c *Client) Directory(ctx context.Context) ([]DirectoryItem, error) {
	var env struct {
		Status string          `json:"status"`
		Items  []DirectoryItem `json:"items"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/api/digital-employee/home/directory", nil, &env); err != nil {
		return nil, err
	}
	return env.Items, nil
}

// AgentInfo 是 Agent 详情里的 agent 对象（只取池需要的字段）。
type AgentInfo struct {
	AgentID       string `json:"agent_id"`
	Name          string `json:"name"`
	Model         string `json:"model"`
	DefaultModel  string `json:"default_model"`
	ConfigVersion int    `json:"config_version"`
	Runtime       struct {
		Location string `json:"location"`
	} `json:"runtime"`
	UsagePayer struct {
		PayerType string `json:"payer_type"`
		Confirmed bool   `json:"confirmed"`
	} `json:"usage_payer"`
	SophcodeAccountStatus string `json:"sophcode_account_status"`
}

// AgentChannel 是 Agent 挂载的频道（kind=direct 即与 owner 的私聊，发消息用它的 ch_id）。
type AgentChannel struct {
	ChID string  `json:"ch_id"`
	Name *string `json:"name"`
	Kind string  `json:"kind"`
}

// AgentDetail 是 GET /api/digital-employee/agents/{id} 的响应。
type AgentDetail struct {
	Status   string         `json:"status"`
	Agent    AgentInfo      `json:"agent"`
	Channels []AgentChannel `json:"channels"`
}

// AgentDetail 取单个 Agent 详情（模型、config_version、频道）。
func (c *Client) AgentDetail(ctx context.Context, agentID string) (*AgentDetail, error) {
	var d AgentDetail
	if err := c.doJSON(ctx, http.MethodGet, "/api/digital-employee/agents/"+url.PathEscape(agentID), nil, &d); err != nil {
		return nil, err
	}
	return &d, nil
}

// SetAgentModel 切 Agent 的默认模型（PATCH …/servers/{srv}/agents/{id}/profile，带乐观锁 version）。
// 返回新的 config_version（响应里的 version）。
func (c *Client) SetAgentModel(ctx context.Context, srv, agentID, modelID string, version int) (int, error) {
	body := map[string]any{"default_model": modelID}
	if version > 0 {
		body["version"] = version
	}
	var out struct {
		Status  string `json:"status"`
		Model   string `json:"model"`
		Version int    `json:"version"`
	}
	path := "/api/digital-employee/servers/" + url.PathEscape(srv) + "/agents/" + url.PathEscape(agentID) + "/profile"
	if err := c.doJSON(ctx, http.MethodPatch, path, body, &out); err != nil {
		return 0, err
	}
	return out.Version, nil
}

// SendResult 是 POST /api/digital-employee/messages/send 的响应。
type SendResult struct {
	Status    string `json:"status"`
	MessageID string `json:"message_id"`
	ChID      string `json:"ch_id"`
	Seq       int64  `json:"seq"`
	Turn      struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	} `json:"turn"`
	Turns []struct {
		ID      string `json:"id"`
		AgentID string `json:"agent_id"`
		Status  string `json:"status"`
	} `json:"turns"`
	Warnings []string `json:"warnings"`
}

// SendMessage 往频道（DM）发一条消息，触发 Agent 运行；返回的 turn.id 即 run_id。
func (c *Client) SendMessage(ctx context.Context, chID, text, muid string) (*SendResult, error) {
	body := map[string]any{"ch_id": chID, "text": text}
	if muid != "" {
		body["muid"] = muid
	}
	var out SendResult
	if err := c.doJSON(ctx, http.MethodPost, "/api/digital-employee/messages/send", body, &out); err != nil {
		return nil, err
	}
	if out.Turn.ID == "" && len(out.Turns) > 0 {
		out.Turn.ID = out.Turns[0].ID
		out.Turn.Status = out.Turns[0].Status
	}
	return &out, nil
}

// RunState 是 GET /api/sophteam/v1/runs/{run_id} 的运行状态。
type RunState struct {
	Status string `json:"status"` // queued | running | done | failed | cancelled …
	RunID  string `json:"run_id"`
	Error  any    `json:"error"`
	Output struct {
		MessageID string `json:"message_id"`
	} `json:"output"`
	Steps     int `json:"steps"`
	ToolCalls int `json:"tool_calls"`
}

// Run 查询一次运行的状态。
func (c *Client) Run(ctx context.Context, runID string) (*RunState, error) {
	var r RunState
	if err := c.doJSON(ctx, http.MethodGet, "/api/sophteam/v1/runs/"+url.PathEscape(runID), nil, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// Terminal 报告运行是否已到终态。
func (r *RunState) Terminal() bool {
	switch strings.ToLower(strings.TrimSpace(r.Status)) {
	case "done", "completed", "succeeded", "failed", "error", "cancelled", "canceled", "stopped", "timeout":
		return true
	}
	return false
}

// Succeeded 报告运行是否成功完成。
func (r *RunState) Succeeded() bool {
	switch strings.ToLower(strings.TrimSpace(r.Status)) {
	case "done", "completed", "succeeded":
		return true
	}
	return false
}

// Member 是消息发送者。
type Member struct {
	MemberKind  string `json:"member_kind"`
	MemberID    string `json:"member_id"`
	DisplayName string `json:"display_name"`
}

// Message 是频道里的一条消息。
type Message struct {
	MessageID string `json:"message_id"`
	Seq       int64  `json:"seq"`
	Kind      string `json:"kind"`
	Text      string `json:"text"`
	Sender    Member `json:"sender"`
	CreatedAt int64  `json:"created_at"`
}

// ChannelMessages 取频道最新 limit 条消息（升序返回；limit≤0 按 50）。
func (c *Client) ChannelMessages(ctx context.Context, chID string, limit int) ([]Message, error) {
	if limit <= 0 {
		limit = 50
	}
	var env struct {
		Status string    `json:"status"`
		Items  []Message `json:"items"`
	}
	path := "/api/digital-employee/channels/" + url.PathEscape(chID) + "/messages?limit=" + strconv.Itoa(limit)
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &env); err != nil {
		return nil, err
	}
	return env.Items, nil
}
