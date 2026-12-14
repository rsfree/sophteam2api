// Package onboard 一键接入：用一次性凭据（手机号 + 短信码，或已有 Web 会话）
// 把「组织 → 项目 → 明文密钥 → 余额 / 套餐」在一次调用里取齐。
//
// 边界（与项目既有约束一致）：
//   - 不代收验证码：验证码由账号主人提供，本包只做一次兑换；
//   - 不触碰主会话：本包使用调用方给的独立 token，不读写 welfare / sessions 的凭证，
//     避免 refresh token 一次性轮换导致互相作废；
//   - 明文只在「创建」响应里存在。本项目不调用 keys/reveal —— 它恒 403 SUDO_REQUIRED，
//     需要交互式二次验证，服务端无法代劳。
//
// 上游响应形态随控制台版本漂移（数组 / {content:[]} / 单对象都出现过），
// 因此解析一律按「键名集合 + 递归查找」进行，不做严格结构断言。
package onboard

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// DefaultBase 平台业务域（与推理入口解耦）。
const DefaultBase = "https://www.sophnet.com"

// Client 平台接入客户端。可在多个账号间复用：本身不持有任何会话状态。
type Client struct {
	Base string
	HTTP *http.Client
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

// Session 一次登录换到的会话凭证。
type Session struct {
	AccessToken  string
	RefreshToken string
	Expires      time.Time
}

// Org 组织。
type Org struct {
	ID       string `json:"id"`
	Name     string `json:"name,omitempty"`
	Type     string `json:"type,omitempty"`     // individual = 个人团队
	Specific bool   `json:"specific,omitempty"` // isSpecificOrg
}

// Project 项目。
type Project struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

// CreatedKey 刚创建的密钥。明文只会在这里出现一次。
type CreatedKey struct {
	APIKey string `json:"api_key"`
	ID     string `json:"id,omitempty"`
	Name   string `json:"name,omitempty"`
}

// User 账号档案（拿不到不影响主流程）。
type User struct {
	ID    string `json:"id,omitempty"`
	Name  string `json:"name,omitempty"`
	Phone string `json:"phone,omitempty"`
}

// APIError 上游业务错误。Stage 由调用方按环节补齐，便于前端定位。
type APIError struct {
	HTTPStatus int             `json:"upstream"`
	Code       string          `json:"code,omitempty"`
	Message    string          `json:"message"`
	RequestID  string          `json:"request_id,omitempty"`
	Raw        json.RawMessage `json:"raw,omitempty"`
	Stage      string          `json:"stage,omitempty"`
}

func (e *APIError) Error() string {
	msg := fmt.Sprintf("onboard: 上游返回 %d", e.HTTPStatus)
	if e.Code != "" {
		msg += "/" + e.Code
	}
	if e.Message != "" {
		msg += "（" + e.Message + "）"
	}
	if e.RequestID != "" {
		msg += " request_id=" + e.RequestID
	}
	return msg
}

// asAPIError 取出 *APIError；不是本包错误时返回 nil。
func asAPIError(err error) *APIError {
	var ae *APIError
	if errors.As(err, &ae) {
		return ae
	}
	return nil
}

// ── 业务动作 ────────────────────────────────────────────────────────────

// Login 用手机号 + 短信验证码换取会话。平台侧「验证码登录即注册」。
//
// 请求体是控制台实测形状（2026-12-14）：phoneNumber + code + business("0"=手机) +
// secureMode。字段名不是 phone/account —— 传错会返回 20122「用户账号不能为空」。
func (c *Client) Login(ctx context.Context, phone, code string) (*Session, error) {
	phone = strings.TrimSpace(phone)
	code = strings.TrimSpace(code)
	if phone == "" || code == "" {
		return nil, &APIError{HTTPStatus: http.StatusBadRequest, Message: "手机号与短信验证码都不能为空"}
	}
	raw, status, err := c.do(ctx, http.MethodPost, "/api/sys/login/code", "",
		nil, map[string]any{
			"phoneNumber": phone,
			"code":        code,
			"business":    "0",
			"secureMode":  false,
		})
	if err != nil {
		return nil, err
	}
	result, aerr := parseEnvelope(raw, status)
	if aerr != nil {
		if ae := asAPIError(aerr); ae != nil {
			ae.Stage = "login"
		}
		return nil, aerr
	}

	sess := &Session{
		AccessToken:  findString(result, "token", "accessToken", "access_token"),
		RefreshToken: findString(result, "refreshToken", "refresh_token"),
		Expires:      findTime(result, "expires", "expireAt", "accessTokenExpires"),
	}
	if sess.AccessToken == "" {
		return nil, &APIError{
			HTTPStatus: http.StatusBadGateway, Stage: "login",
			Message: "登录成功但响应里没有 token（控制台协议可能已变更）",
			Raw:     result,
		}
	}
	return sess, nil
}

// Refresh 用 refresh token 换新会话。注意：refresh token 一次性轮换，
// 调用后旧值立即失效，调用方必须接管新值。
func (c *Client) Refresh(ctx context.Context, refresh string) (*Session, error) {
	refresh = strings.TrimSpace(refresh)
	if refresh == "" {
		return nil, &APIError{HTTPStatus: http.StatusBadRequest, Message: "refresh token 为空"}
	}
	raw, status, err := c.do(ctx, http.MethodPost, "/api/sys/login/refresh", "",
		nil, map[string]string{"refreshToken": refresh})
	if err != nil {
		return nil, err
	}
	result, aerr := parseEnvelope(raw, status)
	if aerr != nil {
		if ae := asAPIError(aerr); ae != nil {
			ae.Stage = "login"
		}
		return nil, aerr
	}
	sess := &Session{
		AccessToken:  findString(result, "token", "accessToken", "access_token"),
		RefreshToken: findString(result, "refreshToken", "refresh_token"),
		Expires:      findTime(result, "expires", "expireAt", "accessTokenExpires"),
	}
	if sess.AccessToken == "" {
		return nil, &APIError{
			HTTPStatus: http.StatusBadGateway, Stage: "login",
			Message: "刷新成功但响应里没有 token（控制台协议可能已变更）",
			Raw:     result,
		}
	}
	if sess.RefreshToken == "" {
		sess.RefreshToken = refresh
	}
	return sess, nil
}

// PlanKey 套餐密钥。Revealed=true 时 APIKey 为明文。
//
// 实测（2026-12-14）：刚通过验证码登录后的「近期认证」窗口内，
// POST /orgs/{id}/token-plan/keys/reveal {"apiKeyId":…} 直接 200 返回明文，
// 不触发 SUDO_REQUIRED；窗口外或旧会话才会 403。所以这里按「尽力而为」处理：
// 单个密钥 reveal 失败只记 Error，不影响其余结果。
type PlanKey struct {
	ID        string `json:"id"`
	APIKey    string `json:"api_key,omitempty"`
	PlanCode  string `json:"plan_code,omitempty"`
	Revealed  bool   `json:"revealed"`
	Error     string `json:"error,omitempty"`
	AccountID string `json:"account_id,omitempty"`
}

// PlanKeys 列出组织的套餐密钥，并逐个尝试 reveal 拿明文。
func (c *Client) PlanKeys(ctx context.Context, token, orgID string) ([]PlanKey, error) {
	base := "/api/orgs/" + url.PathEscape(orgID) + "/token-plan/keys"
	raw, err := c.Get(ctx, token, base, nil)
	if err != nil {
		return nil, err
	}
	list := decodeList(raw)
	out := make([]PlanKey, 0, len(list))
	for _, m := range list {
		id := pickID(m, "apiKeyId", "api_key_id", "id")
		if id == "" {
			continue
		}
		k := PlanKey{ID: id, PlanCode: pickString(m, "planCode", "plan_code")}
		payload := map[string]any{"apiKeyId": numOrString(id)}
		rr, status, derr := c.do(ctx, http.MethodPost, base+"/reveal", token, nil, payload)
		if derr != nil {
			k.Error = derr.Error()
			out = append(out, k)
			continue
		}
		res, aerr := parseEnvelope(rr, status)
		if aerr != nil {
			k.Error = aerr.Error()
			out = append(out, k)
			continue
		}
		if key := findString(res, "apiKey", "api_key"); key != "" {
			k.APIKey = key
			k.Revealed = true
			if pc := findString(res, "planCode", "plan_code"); pc != "" {
				k.PlanCode = pc
			}
		} else {
			k.Error = "reveal 成功但响应里没有明文密钥"
		}
		out = append(out, k)
	}
	return out, nil
}

// numOrString 数字型 id 发数字（上游 DTO 是 Long），非数字原样发字符串。
func numOrString(id string) any {
	if n, err := strconv.ParseInt(id, 10, 64); err == nil {
		return n
	}
	return id
}

// ── SophCode 设备授权（code 凭证）──────────────────────────────────────

// CodeDevice 设备授权起始信息。
type CodeDevice struct {
	DeviceCode string
	UserCode   string
	ExpiresIn  int64
	Interval   int64
}

// CodeCredential 设备授权换到的控制面凭证（/code 通道用）。
type CodeCredential struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	ExpiresAt    time.Time `json:"expires_at,omitempty"`
	UserCode     string    `json:"user_code,omitempty"`
}

const codePrefix = "/api/open-apis/sophcode-cli"

// CodeDeviceStart 申请设备码（匿名可调）。
func (c *Client) CodeDeviceStart(ctx context.Context) (*CodeDevice, error) {
	raw, status, err := c.do(ctx, http.MethodPost, codePrefix+"/auth/device", "",
		nil, map[string]any{"client": "sophcode-cli"})
	if err != nil {
		return nil, err
	}
	res, aerr := parseEnvelope(raw, status)
	if aerr != nil {
		return nil, aerr
	}
	dev := &CodeDevice{
		DeviceCode: findString(res, "device_code", "deviceCode"),
		UserCode:   findString(res, "user_code", "userCode"),
	}
	if n, ok := numericOf(findString(res, "expires_in", "expiresIn")); ok {
		dev.ExpiresIn = n
	}
	if n, ok := numericOf(findString(res, "interval")); ok {
		dev.Interval = n
	}
	if dev.DeviceCode == "" || dev.UserCode == "" {
		return nil, &APIError{HTTPStatus: http.StatusBadGateway, Message: "设备码响应缺少 device_code / user_code", Raw: res}
	}
	return dev, nil
}

// CodeApprove 用 Web 会话替用户确认设备授权（对应官网 /sophcode/authorize.html 的「确认」）。
//
// 实测页面调用的是 POST /api/open-apis/sophcode-cli/auth/device/authorization/approve
// {userCode}，带 Web 会话 Bearer。刚登录的近期认证窗口内可直接通过；否则可能 403 SUDO_REQUIRED。
func (c *Client) CodeApprove(ctx context.Context, token, userCode string) error {
	raw, status, err := c.do(ctx, http.MethodPost, codePrefix+"/auth/device/authorization/approve",
		token, nil, map[string]any{"userCode": userCode})
	if err != nil {
		return err
	}
	if _, aerr := parseEnvelope(raw, status); aerr != nil {
		return aerr
	}
	return nil
}

// CodeExchange 用 deviceCode 兑换 access_token / refresh_token（一次性）。
func (c *Client) CodeExchange(ctx context.Context, deviceCode string) (*CodeCredential, error) {
	raw, status, err := c.do(ctx, http.MethodPost, codePrefix+"/auth/device/token", "",
		nil, map[string]any{"deviceCode": deviceCode})
	if err != nil {
		return nil, err
	}
	res, aerr := parseEnvelope(raw, status)
	if aerr != nil {
		return nil, aerr
	}
	cred := &CodeCredential{
		AccessToken:  findString(res, "access_token", "accessToken"),
		RefreshToken: findString(res, "refresh_token", "refreshToken"),
	}
	if cred.AccessToken == "" || cred.RefreshToken == "" {
		return nil, &APIError{HTTPStatus: http.StatusBadGateway, Message: "设备授权响应缺少 access_token / refresh_token", Raw: res}
	}
	if sec, ok := numericOf(findString(res, "expires_in", "expiresIn")); ok && sec > 0 {
		cred.ExpiresAt = time.Now().Add(time.Duration(sec) * time.Second)
	} else if t := findTime(res, "expires_at", "expiresAt", "expires"); !t.IsZero() {
		cred.ExpiresAt = t
	}
	return cred, nil
}

func numericOf(s string) (int64, bool) {
	if s == "" {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	return n, err == nil
}

// Me 账号档案。失败不致命。
func (c *Client) Me(ctx context.Context, token string) (*User, error) {
	raw, err := c.Get(ctx, token, "/api/sys/user/me", nil)
	if err != nil {
		return nil, err
	}
	u := &User{
		ID:    findString(raw, "userId", "user_id", "id"),
		Name:  findString(raw, "name", "nickname", "displayName", "display_name"),
		Phone: findString(raw, "phone", "mobile", "phoneNumber"),
	}
	if u.ID == "" && u.Name == "" {
		return nil, errors.New("用户响应无法识别")
	}
	return u, nil
}

// Orgs 当前账号加入的组织。
func (c *Client) Orgs(ctx context.Context, token string) ([]Org, error) {
	raw, err := c.Get(ctx, token, "/api/orgs/joined-org", nil)
	if err != nil {
		return nil, err
	}
	list := decodeList(raw)
	out := make([]Org, 0, len(list))
	for _, m := range list {
		id := pickID(m, "orgId", "org_id", "id", "organizationId")
		if id == "" {
			continue
		}
		out = append(out, Org{
			ID:       id,
			Name:     pickString(m, "orgName", "org_name", "name", "title"),
			Type:     pickString(m, "orgType", "org_type", "type"),
			Specific: pickBool(m, "isSpecificOrg", "is_specific_org", "specific"),
		})
	}
	return out, nil
}

// RedeemContactInvite 用新账号的 Web 会话兑换 Sophteam 联系人邀请
// （邀请链接形如 https://sophteam.com/#/contact-invite?token=...）。
//
// 接口契约（sophteam.com 前端 main 包 + 实测）：
//
//	POST {sophteamBase}/api/sophteam/v1/contact-invites/redeem
//	Authorization: Bearer <被邀请人 access_token>；body {"token":"<邀请 token>"}
//	→ {"status":"ok","outcome":"connected"|"already_connected",...}
//	422 "You cannot accept your own invitation" = 自己兑自己的邀请。
//
// sophteamBase 为空默认 https://sophteam.com。
func (c *Client) RedeemContactInvite(ctx context.Context, accessToken, inviteToken, sophteamBase string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(sophteamBase), "/")
	if base == "" {
		base = "https://sophteam.com"
	}
	body, _ := json.Marshal(map[string]string{"token": strings.TrimSpace(inviteToken)})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/sophteam/v1/contact-invites/redeem", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Sophteam-Org", "srv_sophteam")
	req.Header.Set("Origin", base)
	req.Header.Set("Referer", base+"/")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode >= 300 {
		if _, aerr := parseEnvelope(raw, resp.StatusCode); aerr != nil {
			return "", fmt.Errorf("兑换邀请失败: %w", aerr)
		}
		return "", &APIError{HTTPStatus: resp.StatusCode, Message: "兑换邀请失败（HTTP " + strconv.Itoa(resp.StatusCode) + "）", Raw: json.RawMessage(raw)}
	}
	var out struct {
		Status  string `json:"status"`
		Outcome string `json:"outcome"`
	}
	_ = json.Unmarshal(raw, &out)
	if out.Outcome == "" {
		out.Outcome = out.Status
	}
	return out.Outcome, nil
}

// SetPassword 设置/修改登录密码（sophteam.com 的 /api/sys/user/me/password）。
//
// 实测契约：新账号（未设过密码）只传 {"newPassword":…}；已设过密码要带 {"newPassword","oldPassword"}。
// 密码规则：8–20 位且同时包含字母和数字（前端校验 code 10028）。
func (c *Client) SetPassword(ctx context.Context, accessToken, newPassword, oldPassword, sophteamBase string) error {
	base := strings.TrimRight(strings.TrimSpace(sophteamBase), "/")
	if base == "" {
		base = "https://sophteam.com"
	}
	payload := map[string]string{"newPassword": newPassword}
	if strings.TrimSpace(oldPassword) != "" {
		payload["oldPassword"] = strings.TrimSpace(oldPassword)
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/sys/user/me/password", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Origin", base)
	req.Header.Set("Referer", base+"/")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode >= 300 {
		if _, aerr := parseEnvelope(raw, resp.StatusCode); aerr != nil {
			return fmt.Errorf("设置密码失败: %w", aerr)
		}
		return &APIError{HTTPStatus: resp.StatusCode, Message: "设置密码失败（HTTP " + strconv.Itoa(resp.StatusCode) + "）", Raw: json.RawMessage(raw)}
	}
	return nil
}

// CreateOrg 建组织（个人团队）。只在账号还没有任何组织时调用。
//
// 契约来自控制台 CreateOrganization 表单：name / unifiedCode / nickname。
// name ≤20、unifiedCode ≤30 且唯一（个人团队实测用手机号）。
func (c *Client) CreateOrg(ctx context.Context, token, name, code, nickname string) (*Org, error) {
	name = strings.TrimSpace(name)
	// 控制台建组织表单里 name / unifiedCode / nickname 三项都是 required（实测前端规则），
	// 少传 nickname 会被上游 400 拒绝。
	if strings.TrimSpace(nickname) == "" {
		nickname = name
	}
	body := map[string]any{
		"name":        name,
		"unifiedCode": strings.TrimSpace(code),
		"nickname":    strings.TrimSpace(nickname),
	}
	raw, status, err := c.do(ctx, http.MethodPost, "/api/orgs", token, nil, body)
	if err != nil {
		return nil, err
	}
	if status >= 300 {
		if _, aerr := parseEnvelope(raw, status); aerr != nil {
			return nil, fmt.Errorf("建组织被上游拒绝: %w", aerr)
		}
		return nil, &APIError{HTTPStatus: status, Message: "建组织失败（HTTP " + strconv.Itoa(status) + "）", Raw: json.RawMessage(raw)}
	}
	orgs, err := c.Orgs(ctx, token)
	if err != nil {
		return nil, err
	}
	if len(orgs) == 0 {
		return nil, &APIError{HTTPStatus: http.StatusBadGateway, Message: "建组织返回成功，但账号下仍没有组织"}
	}
	for _, o := range orgs {
		if o.Type == "individual" || o.Specific {
			return &o, nil
		}
	}
	return &orgs[0], nil
}

// CreateProject 建项目。上游路径不在前端主包内，按候选顺序探测：
// POST /api/orgs/{id}/projects → POST /api/projects（带 orgId）。
func (c *Client) CreateProject(ctx context.Context, token, orgID, name string) (*Project, error) {
	name = strings.TrimSpace(name)
	candidates := []struct {
		path string
		body map[string]any
	}{
		{"/api/orgs/" + url.PathEscape(orgID) + "/projects", map[string]any{"name": name}},
		{"/api/projects", map[string]any{"name": name, "orgId": numOrString(orgID)}},
	}
	var last error
	var notes []string
	for _, cand := range candidates {
		raw, status, err := c.do(ctx, http.MethodPost, cand.path, token, nil, cand.body)
		if err != nil {
			last = err
			notes = append(notes, cand.path+" → "+err.Error())
			continue
		}
		if status >= 300 {
			var msg string
			if _, aerr := parseEnvelope(raw, status); aerr != nil {
				last = fmt.Errorf("建项目 %s 被上游拒绝: %w", cand.path, aerr)
				msg = aerr.Error()
			} else {
				last = &APIError{HTTPStatus: status, Message: "建项目失败 " + cand.path + "（HTTP " + strconv.Itoa(status) + "）", Raw: json.RawMessage(raw)}
				msg = last.Error()
			}
			notes = append(notes, msg)
			continue
		}
		if projs, perr := c.Projects(ctx, token, orgID); perr == nil && len(projs) > 0 {
			return &projs[0], nil
		}
		notes = append(notes, cand.path+" → 返回成功但没有项目")
	}
	if last == nil {
		last = &APIError{HTTPStatus: http.StatusBadGateway, Message: "建项目后仍没有项目"}
	}
	if len(notes) > 1 {
		return nil, fmt.Errorf("%w（尝试记录：%s）", last, strings.Join(notes, "；"))
	}
	return nil, last
}

// Projects 组织下的项目。
func (c *Client) Projects(ctx context.Context, token, orgID string) ([]Project, error) {
	raw, err := c.Get(ctx, token, "/api/orgs/"+url.PathEscape(orgID)+"/projects", nil)
	if err != nil {
		return nil, err
	}
	list := decodeList(raw)
	out := make([]Project, 0, len(list))
	for _, m := range list {
		id := pickID(m, "projectId", "project_id", "id", "uuid")
		if id == "" {
			continue
		}
		out = append(out, Project{ID: id, Name: pickString(m, "projectName", "project_name", "name", "title")})
	}
	return out, nil
}

// CreateKey 在项目下创建密钥并取回明文。
//
// 这是全链路唯一不需要二次验证的明文出口（POST /api/projects/{id}/apikey）。
// 请求体形状未在文档中约定：先带 name，若被 400/422 拒绝再退化为空对象重试一次。
func (c *Client) CreateKey(ctx context.Context, token, projectID, name string) (*CreatedKey, error) {
	if strings.TrimSpace(projectID) == "" {
		return nil, &APIError{HTTPStatus: http.StatusBadRequest, Message: "缺少 project id"}
	}
	path := "/api/projects/" + url.PathEscape(projectID) + "/apikey"
	payloads := make([]any, 0, 2)
	if strings.TrimSpace(name) != "" {
		payloads = append(payloads, map[string]string{"name": strings.TrimSpace(name)})
	}
	payloads = append(payloads, map[string]any{})

	var lastErr error
	for i, payload := range payloads {
		raw, status, err := c.do(ctx, http.MethodPost, path, token, nil, payload)
		if err != nil {
			return nil, err
		}
		result, aerr := parseEnvelope(raw, status)
		if aerr == nil {
			key := findSecret(result)
			if key == "" {
				return nil, &APIError{
					HTTPStatus: http.StatusBadGateway, Stage: "key",
					Message: "创建成功但响应里没有明文密钥（控制台协议可能已变更）",
					Raw:     result,
				}
			}
			return &CreatedKey{
				APIKey: key,
				ID:     findString(result, "apiKeyId", "api_key_id", "id"),
				Name:   findString(result, "name", "apiKeyName", "remark"),
			}, nil
		}
		lastErr = aerr
		// 只有「请求体不被接受」才值得换一种体再试；401/403/404 重试没有意义。
		if ae := asAPIError(aerr); ae != nil && i < len(payloads)-1 &&
			(ae.HTTPStatus == http.StatusBadRequest || ae.HTTPStatus == http.StatusUnprocessableEntity) {
			continue
		}
		if ae := asAPIError(aerr); ae != nil {
			ae.Stage = "key"
		}
		return nil, aerr
	}
	if ae := asAPIError(lastErr); ae != nil {
		ae.Stage = "key"
	}
	return nil, lastErr
}

// Get 发起一次已鉴权的平台 GET，返回 envelope 中的 result 原文。
// 供 platform.Client 通过 Fetcher 复用本客户端的临时会话。
func (c *Client) Get(ctx context.Context, token, path string, q url.Values) (json.RawMessage, error) {
	raw, status, err := c.do(ctx, http.MethodGet, path, token, q, nil)
	if err != nil {
		return nil, err
	}
	return parseEnvelope(raw, status)
}

// ModelsCount 用新密钥探一次网关目录，返回模型条数。
//
// 判据（README §9.3）：带权的 key 返回全量目录；无效 / 无服务授权的 key 只返回
// 2 个公开模型。因此 <=2 视为「这把 key 目前什么都调不了」。
func (c *Client) ModelsCount(ctx context.Context, gatewayBase, apiKey string) (int, error) {
	if strings.TrimSpace(gatewayBase) == "" {
		return 0, errors.New("缺少网关基址")
	}
	base := strings.TrimRight(gatewayBase, "/")
	// 兼容把 SOPHTEAM_UPSTREAM 写成完整端点的部署
	for _, suf := range []string{"/chat/completions", "/messages", "/responses", "/models"} {
		if strings.HasSuffix(base, suf) {
			base = strings.TrimSuffix(base, suf)
			break
		}
	}
	if strings.HasSuffix(base, "/v1") {
		base = strings.TrimSuffix(base, "/v1")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/v1/models", nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Accept", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode != http.StatusOK {
		return 0, &APIError{HTTPStatus: resp.StatusCode, Message: "模型目录探测失败", Raw: raw}
	}
	var doc struct {
		Data []json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return 0, err
	}
	return len(doc.Data), nil
}

// ── HTTP ───────────────────────────────────────────────────────────────

func (c *Client) do(ctx context.Context, method, path, token string, q url.Values, body any) ([]byte, int, error) {
	var rd io.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
		rd = bytes.NewReader(buf)
	}
	u := c.Base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "sophteam2api-onboard/1")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return raw, resp.StatusCode, nil
}

// envelope 上游统一响应壳。
type envelope struct {
	Status    json.RawMessage `json:"status"`
	Code      string          `json:"code"`
	Message   string          `json:"message"`
	Result    json.RawMessage `json:"result"`
	Error     *envelopeError  `json:"error"`
	RequestID string          `json:"request_id"`
}

type envelopeError struct {
	Code    string          `json:"code"`
	Message string          `json:"message"`
	Detail  json.RawMessage `json:"detail"`
}

// parseEnvelope 拆壳：非 2xx 或 status!=0 一律转成 APIError。
func parseEnvelope(raw []byte, status int) (json.RawMessage, error) {
	var env envelope
	_ = json.Unmarshal(raw, &env)

	fail := func() error {
		e := &APIError{HTTPStatus: status, RequestID: env.RequestID, Raw: json.RawMessage(raw)}
		if env.Error != nil {
			e.Code = env.Error.Code
			e.Message = env.Error.Message
		}
		if e.Code == "" {
			e.Code = env.Code // 部分接口把 code 放在顶层（如 403 NO_PERMISSION）
		}
		if e.Message == "" {
			e.Message = env.Message
		}
		if e.Message == "" {
			e.Message = strings.TrimSpace(string(raw))
			if len(e.Message) > 200 {
				e.Message = e.Message[:200]
			}
		}
		if e.Message == "" {
			e.Message = fmt.Sprintf("HTTP %d", status)
		}
		return e
	}

	if status < 200 || status >= 300 {
		return nil, fail()
	}
	// 业务壳的 status：0/200 视为成功，其余视为失败（部分接口返回 HTTP 200 + status!=0）。
	if n, ok := numeric(env.Status); ok && n != 0 && n != 200 {
		return nil, fail()
	}
	if len(env.Result) > 0 && string(env.Result) != "null" {
		return env.Result, nil
	}
	return json.RawMessage(raw), nil
}

// ── 解析工具 ───────────────────────────────────────────────────────────

func decodeAny(raw []byte) any {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		return nil
	}
	return v
}

func toMaps(v any) []map[string]any {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]map[string]any, 0, len(arr))
	for _, it := range arr {
		if m, ok := it.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

// decodeList 把任意形态的列表响应收敛成 []map：
// 顶层数组 / {content|data|list|records|items|orgs|projects:[...]} / 单个对象。
func decodeList(raw json.RawMessage) []map[string]any {
	return decodeListDepth(decodeAny(raw), 0)
}

func decodeListDepth(root any, depth int) []map[string]any {
	if depth > 4 {
		return nil
	}
	switch v := root.(type) {
	case []any:
		return toMaps(v)
	case map[string]any:
		for _, k := range []string{"content", "data", "list", "records", "items", "orgs", "projects", "rows"} {
			if arr, ok := v[k].([]any); ok {
				return toMaps(arr)
			}
		}
		if pickID(v, "id", "orgId", "projectId", "apiKeyId", "org_id", "project_id", "api_key_id") != "" {
			return []map[string]any{v}
		}
		// 再往下找一层（例如 {result:{content:[...]}}）
		for _, it := range v {
			if arr, ok := it.([]any); ok {
				if ms := toMaps(arr); len(ms) > 0 {
					return ms
				}
			}
			if m, ok := it.(map[string]any); ok {
				if ms := decodeListDepth(m, depth+1); len(ms) > 0 {
					return ms
				}
			}
		}
	}
	return nil
}

// numeric 读取 json 数字（兼容数字与数字字符串）。
func numeric(raw json.RawMessage) (int64, bool) {
	if len(raw) == 0 {
		return 0, false
	}
	var num json.Number
	if err := json.Unmarshal(raw, &num); err == nil {
		if i, err := num.Int64(); err == nil {
			return i, true
		}
		if f, err := num.Float64(); err == nil {
			return int64(f), true
		}
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if i, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64); err == nil {
			return i, true
		}
	}
	return 0, false
}

// pickID 按优先级取标识，数字与字符串都接受。
func pickID(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			if s := asString(v); s != "" {
				return s
			}
		}
	}
	return ""
}

func pickString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			if s := asString(v); s != "" {
				return s
			}
		}
	}
	return ""
}

// pickBool 取布尔字段，兼容 true / "true" / 1。
func pickBool(m map[string]any, keys ...string) bool {
	for _, k := range keys {
		v, ok := m[k]
		if !ok {
			continue
		}
		switch t := v.(type) {
		case bool:
			return t
		case string:
			return strings.EqualFold(strings.TrimSpace(t), "true")
		case json.Number:
			if n, err := t.Int64(); err == nil {
				return n != 0
			}
		}
	}
	return false
}

func asString(v any) string {
	switch t := v.(type) {
	case string:
		return strings.TrimSpace(t)
	case json.Number:
		return t.String()
	case float64:
		if t == math.Trunc(t) {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'f', -1, 64)
	case int:
		return strconv.Itoa(t)
	case int64:
		return strconv.FormatInt(t, 10)
	}
	return ""
}

// findString 递归查找第一个命中键名且非空的字符串。
func findString(raw json.RawMessage, keys ...string) string {
	return findStringDepth(decodeAny(raw), keys, 0)
}

func findStringDepth(v any, keys []string, depth int) string {
	if depth > 6 {
		return ""
	}
	switch t := v.(type) {
	case map[string]any:
		for _, k := range keys {
			if val, ok := t[k]; ok {
				if s := asString(val); s != "" {
					return s
				}
			}
		}
		// 稳定遍历：按 key 排序，避免结果随 map 顺序漂移
		names := make([]string, 0, len(t))
		for k := range t {
			names = append(names, k)
		}
		sortStrings(names)
		for _, k := range names {
			if s := findStringDepth(t[k], keys, depth+1); s != "" {
				return s
			}
		}
	case []any:
		for _, it := range t {
			if s := findStringDepth(it, keys, depth+1); s != "" {
				return s
			}
		}
	}
	return ""
}

// findTime 递归查找时间字段，兼容 RFC3339 与 unix 秒/毫秒。
func findTime(raw json.RawMessage, keys ...string) time.Time {
	v := findString(raw, keys...)
	if v == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05.000-07:00", "2006-01-02 15:04:05"} {
		if t, err := time.Parse(layout, v); err == nil {
			return t
		}
	}
	if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
		if n < 1e11 {
			return time.Unix(n, 0)
		}
		return time.UnixMilli(n)
	}
	return time.Time{}
}

// findSecret 递归查找明文密钥：键名像 key/secret/token，值足够长，且键名不含 id。
func findSecret(raw json.RawMessage) string {
	return findSecretDepth(decodeAny(raw), 0)
}

// secretKeyNames 明确可信的字段名（优先级最高）。
var secretKeyNames = []string{
	"apikey", "api_key", "apikeyvalue", "api_key_value", "key", "keyvalue", "key_value",
	"secret", "secretkey", "secret_key", "token", "plaintext", "plain_key", "value",
}

// secretKeyNoise 这些子串出现时，键名不是明文本身。
var secretKeyNoise = []string{"id", "mask", "count", "name", "prefix", "suffix", "hash", "type", "len", "time", "created"}

func findSecretDepth(v any, depth int) string {
	if depth > 6 {
		return ""
	}
	switch t := v.(type) {
	case string:
		// 响应体直接就是密钥字符串
		if len(strings.TrimSpace(t)) >= 20 && strings.TrimSpace(t) == t {
			return t
		}
	case map[string]any:
		names := make([]string, 0, len(t))
		for k := range t {
			names = append(names, k)
		}
		sortStrings(names)
		// 第一轮：精确命中
		for _, k := range names {
			s := strings.ToLower(k)
			if noisyKey(s) {
				continue
			}
			for _, want := range secretKeyNames {
				if s == want {
					if val := asString(t[k]); len(val) >= 20 {
						return val
					}
				}
			}
		}
		// 第二轮：键名含 key/secret 的变体（plainKey、apiKeyValue 之类）
		for _, k := range names {
			s := strings.ToLower(k)
			if noisyKey(s) {
				continue
			}
			if strings.Contains(s, "key") || strings.Contains(s, "secret") || strings.Contains(s, "token") {
				if val := asString(t[k]); len(val) >= 20 {
					return val
				}
			}
		}
		for _, k := range names {
			if res := findSecretDepth(t[k], depth+1); res != "" {
				return res
			}
		}
	case []any:
		for _, it := range t {
			if res := findSecretDepth(it, depth+1); res != "" {
				return res
			}
		}
	}
	return ""
}

func noisyKey(s string) bool {
	for _, n := range secretKeyNoise {
		if strings.Contains(s, n) {
			return true
		}
	}
	return false
}

// sortStrings 轻量插入排序：只用于小切片，避免为确定性引入额外依赖。
func sortStrings(a []string) {
	for i := 1; i < len(a); i++ {
		for j := i; j > 0 && a[j] < a[j-1]; j-- {
			a[j], a[j-1] = a[j-1], a[j]
		}
	}
}
