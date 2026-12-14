// Package sms 封装接码平台（豪猪 haozhuma）的取号 / 收码 / 释放接口。
//
// 平台文档：https://www.showdoc.com.cn/haozhuma
//
//	登录     GET https://<host>/sms/?api=login&user=&pass=            → token（固定值，缓存即可）
//	摘要     GET ...?api=getSummary&token=                           → money / num
//	取号     GET ...?api=getPhone&token=&sid=<项目ID>[&isp=&Province=…] → phone / sp / phone_gsd
//	指定号码 GET ...?api=getPhone&token=&sid=&phone=                  → 再次占用同一号码
//	收码     GET ...?api=getMessage&token=&sid=&phone=                → sms / yzm（每 15 秒查一次）
//	释放     GET ...?api=cancelRecv&token=&sid=&phone=
//	拉黑     GET ...?api=addBlacklist&token=&sid=&phone=
//
// 只做 SMS 接收，不负责触发目标站点发码（那一步在目标站官网登录页，受阿里云验证约束）。
package sms

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ErrNoCode 表示平台还没收到短信（或还没识别出数字验证码），调用方应稍后重试。
var ErrNoCode = errors.New("sms: 暂未收到验证码")

// Config 豪猪平台配置。Base 默认 https://api.haozhuma.com。
type Config struct {
	Base string
	User string
	Pass string
	SID  string // 项目ID（网页上按短信签名创建）
	HTTP *http.Client
	Logf func(string, ...any)
}

// Client 豪猪接码客户端。并发安全；token 只需登录一次。
type Client struct {
	cfg Config

	mu    sync.Mutex
	token string
}

// New 构造；cfg 为空时 Configured() 返回 false。
func New(cfg Config) *Client {
	cfg.Base = strings.TrimRight(strings.TrimSpace(cfg.Base), "/")
	if cfg.Base == "" {
		cfg.Base = "https://api.haozhuma.com"
	}
	if cfg.HTTP == nil {
		cfg.HTTP = &http.Client{Timeout: 20 * time.Second}
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	return &Client{cfg: cfg}
}

// Configured 是否已配置账号密码与项目 ID。
func (c *Client) Configured() bool {
	return c != nil && c.cfg.User != "" && c.cfg.Pass != "" && strings.TrimSpace(c.cfg.SID) != ""
}

// DefaultSID 配置里的默认项目 ID（请求可覆盖）。
func (c *Client) DefaultSID() string { return c.cfg.SID }

// Number 取到的号码。
type Number struct {
	Phone     string `json:"phone"`
	SID       string `json:"sid"`
	SP        string `json:"sp,omitempty"`
	Province  string `json:"province,omitempty"`
	Country   string `json:"country,omitempty"`
	CountryQu string `json:"country_qu,omitempty"`
}

// Summary 账号摘要。
type Summary struct {
	Money string `json:"money"`
	Num   int    `json:"num"`
}

// APIError 平台返回的失败。
type APIError struct {
	Code int    `json:"code"`
	Msg  string `json:"msg"`
}

func (e *APIError) Error() string {
	return fmt.Sprintf("豪猪平台 code=%d: %s", e.Code, e.Msg)
}

// Login 取固定 token（缓存）。
func (c *Client) Login(ctx context.Context) (string, error) {
	c.mu.Lock()
	if c.token != "" {
		t := c.token
		c.mu.Unlock()
		return t, nil
	}
	c.mu.Unlock()

	raw, err := c.get(ctx, url.Values{"api": {"login"}, "user": {c.cfg.User}, "pass": {c.cfg.Pass}})
	if err != nil {
		return "", err
	}
	tok := str(raw.get("token"))
	if tok == "" {
		return "", fmt.Errorf("sms: 登录响应缺 token: %s", truncate(string(raw.body), 120))
	}
	c.mu.Lock()
	c.token = tok
	c.mu.Unlock()
	return tok, nil
}

// Summary 余额与最大区号数量。
func (c *Client) Summary(ctx context.Context) (*Summary, error) {
	raw, err := c.authed(ctx, url.Values{"api": {"getSummary"}})
	if err != nil {
		return nil, err
	}
	n, _ := strconv.Atoi(fmt.Sprint(raw.get("num")))
	return &Summary{Money: str(raw.get("money")), Num: n}, nil
}

// RentOptions 取号的可选过滤条件（留空表示不限）。
type RentOptions struct {
	SID        string
	ISP        string // 1=移动 2=联通 3=电信（见运营商参数表）
	Province   string // 省份代码，如 44=广东
	Ascription string // 1=虚拟号 2=实卡
}

// Rent 取一个号码。
func (c *Client) Rent(ctx context.Context, opt RentOptions) (*Number, error) {
	p := url.Values{"api": {"getPhone"}, "sid": {c.sid(opt.SID)}}
	if opt.ISP != "" {
		p.Set("isp", opt.ISP)
	}
	if opt.Province != "" {
		p.Set("Province", opt.Province)
	}
	if opt.Ascription != "" {
		p.Set("ascription", opt.Ascription)
	}
	raw, err := c.authed(ctx, p)
	if err != nil {
		return nil, err
	}
	ph := str(raw.get("phone"))
	if ph == "" {
		return nil, fmt.Errorf("sms: 取号响应缺 phone: %s", truncate(string(raw.body), 120))
	}
	return &Number{
		Phone: ph, SID: str(raw.get("sid")), SP: str(raw.get("sp")),
		Province: str(raw.get("phone_gsd")), Country: str(raw.get("country_name")), CountryQu: str(raw.get("country_qu")),
	}, nil
}

// Assign 指定号码（再次占用同一号码，占用成功后才能读验证码）。
func (c *Client) Assign(ctx context.Context, phone, sid string) (*Number, error) {
	raw, err := c.authed(ctx, url.Values{"api": {"getPhone"}, "sid": {c.sid(sid)}, "phone": {phone}})
	if err != nil {
		return nil, err
	}
	ph := str(raw.get("phone"))
	if ph == "" {
		ph = phone
	}
	return &Number{Phone: ph, SID: str(raw.get("sid")), SP: str(raw.get("sp")), Province: str(raw.get("phone_gsd"))}, nil
}

// Message 一次收码结果。
type Message struct {
	Code string // 数字验证码
	SMS  string // 完整短信内容
}

var digitsRe = regexp.MustCompile(`\d{4,8}`)

// Code 读取验证码；平台尚未收到短信时返回 ErrNoCode。
func (c *Client) Code(ctx context.Context, phone, sid string) (*Message, error) {
	raw, err := c.authed(ctx, url.Values{"api": {"getMessage"}, "sid": {c.sid(sid)}, "phone": {phone}})
	if err != nil {
		return nil, err
	}
	smsText := str(raw.get("sms"))
	code := str(raw.get("yzm"))
	if code == "" && smsText != "" {
		// 平台没识别出 yzm 时自己从短信正文里抠一段 4–8 位数字
		if m := digitsRe.FindString(smsText); m != "" {
			code = m
		}
	}
	if code == "" {
		return nil, ErrNoCode
	}
	return &Message{Code: code, SMS: smsText}, nil
}

// Release 释放号码（下次仍可能分到）。
func (c *Client) Release(ctx context.Context, phone, sid string) error {
	_, err := c.authed(ctx, url.Values{"api": {"cancelRecv"}, "sid": {c.sid(sid)}, "phone": {phone}})
	return err
}

// Blacklist 拉黑号码（不再分配给本账号）。
func (c *Client) Blacklist(ctx context.Context, phone, sid string) error {
	_, err := c.authed(ctx, url.Values{"api": {"addBlacklist"}, "sid": {c.sid(sid)}, "phone": {phone}})
	return err
}

func (c *Client) sid(v string) string {
	if strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return c.cfg.SID
}

// rawResp 保留原始响应，便于错误提示里带片段。
type rawResp struct {
	m    map[string]any
	body []byte
}

func (r rawResp) get(k string) any { return r.m[k] }

func (c *Client) authed(ctx context.Context, p url.Values) (rawResp, error) {
	tok, err := c.Login(ctx)
	if err != nil {
		return rawResp{}, err
	}
	p.Set("token", tok)
	return c.get(ctx, p)
}

func (c *Client) get(ctx context.Context, p url.Values) (rawResp, error) {
	u := c.cfg.Base + "/sms/?" + p.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return rawResp{}, err
	}
	resp, err := c.cfg.HTTP.Do(req)
	if err != nil {
		return rawResp{}, fmt.Errorf("sms: 请求失败: %w", err)
	}
	defer resp.Body.Close()
	buf, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var m map[string]any
	if err := json.Unmarshal(buf, &m); err != nil {
		return rawResp{}, fmt.Errorf("sms: 响应不是 JSON（HTTP %d）: %s", resp.StatusCode, truncate(string(buf), 120))
	}
	out := rawResp{m: map[string]any{}, body: buf}
	// 有些接口把结果包在 data 里，有些在顶层：取并集
	if data, ok := m["data"].(map[string]any); ok {
		for k, v := range data {
			out.m[k] = v
		}
	}
	for k, v := range m {
		if k == "data" {
			continue
		}
		out.m[k] = v
	}
	if !okCode(out.m["code"]) {
		return out, &APIError{Code: intOf(out.m["code"]), Msg: str(out.m["msg"])}
	}
	return out, nil
}

// okCode：平台 code 可能是数字 0/200 或字符串 "0"/"200"/"success"。
func okCode(v any) bool {
	switch t := v.(type) {
	case nil:
		return true
	case float64:
		return t == 0 || t == 200
	case int:
		return t == 0 || t == 200
	case string:
		s := strings.TrimSpace(strings.ToLower(t))
		return s == "0" || s == "200" || s == "success"
	}
	return false
}

func str(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(t)
	case float64:
		if t == float64(int64(t)) {
			return strconv.FormatInt(int64(t), 10)
		}
		return fmt.Sprint(t)
	default:
		return strings.TrimSpace(fmt.Sprint(t))
	}
}

func intOf(v any) int {
	switch t := v.(type) {
	case float64:
		return int(t)
	case string:
		n, _ := strconv.Atoi(strings.TrimSpace(t))
		return n
	}
	return 0
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
