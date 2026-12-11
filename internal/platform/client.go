// Package platform 访问 SophNet 平台侧接口（组织余额、用量统计）。
//
// 边界：平台接口只认 Web 会话 JWT，不接受 stkp 密钥。
//
//	GET /api/orgs/{orgId}/balance
//	GET /api/usages/{stats,models,apikeys,members,detail}?orgId=
//
// 凭证不在此维护 —— refresh token 是**一次性轮换**的，若本包独立续期会与
// 福利中心互相作废对方 token。故通过 Fetcher 借道 welfare.Client 的唯一会话。
package platform

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
)

// Fetcher 发起一次已鉴权的平台 GET，返回 envelope 中的 result。
type Fetcher func(ctx context.Context, path string, q url.Values) (json.RawMessage, error)

// Balance 组织余额。
type Balance struct {
	CurrentBalance            float64 `json:"current_balance"`
	CurrentBalanceWithoutGift float64 `json:"current_balance_without_gift"`
	CurrentGiftBalance        float64 `json:"current_gift_balance"`
	CurrentDebt               float64 `json:"current_debt"`
	BalanceThreshold          float64 `json:"balance_threshold"`
	CreditLimit               float64 `json:"credit_limit"`
	CreditLimitScope          string  `json:"credit_limit_scope"`
	CreditLimitLocked         bool    `json:"credit_limit_locked"`
}

// Client 平台只读客户端。
type Client struct {
	OrgID string
	Fetch Fetcher
}

// Configured 是否可用。
func (c *Client) Configured() bool {
	return c != nil && c.OrgID != "" && c.Fetch != nil
}

// Balance 查询组织余额。
func (c *Client) Balance(ctx context.Context) (*Balance, error) {
	if !c.Configured() {
		return nil, fmt.Errorf("未配置组织 id 或会话凭据")
	}
	raw, err := c.Fetch(ctx, "/api/orgs/"+c.OrgID+"/balance", nil)
	if err != nil {
		return nil, err
	}
	var r struct {
		CurrentBalance            float64 `json:"currentBalance"`
		CurrentBalanceWithoutGift float64 `json:"currentBalanceWithoutGift"`
		CurrentGiftBalance        float64 `json:"currentGiftBalance"`
		CurrentDebt               float64 `json:"currentDebt"`
		BalanceThreshold          float64 `json:"balanceThreshold"`
		CreditLimit               float64 `json:"creditLimit"`
		CreditLimitScope          string  `json:"creditLimitScope"`
		CreditLimitLocked         bool    `json:"creditLimitLocked"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, fmt.Errorf("余额响应无法解析: %w", err)
	}
	return &Balance{
		CurrentBalance:            r.CurrentBalance,
		CurrentBalanceWithoutGift: r.CurrentBalanceWithoutGift,
		CurrentGiftBalance:        r.CurrentGiftBalance,
		CurrentDebt:               r.CurrentDebt,
		BalanceThreshold:          r.BalanceThreshold,
		CreditLimit:               r.CreditLimit,
		CreditLimitScope:          r.CreditLimitScope,
		CreditLimitLocked:         r.CreditLimitLocked,
	}, nil
}

// usagePaths 允许的用量维度。
var usagePaths = map[string]string{
	"stats":   "/api/usages/stats",
	"models":  "/api/usages/models",
	"apikeys": "/api/usages/apikeys",
	"members": "/api/usages/members",
	"detail":  "/api/usages/detail",
}

// UsageKinds 返回支持的维度名（供面板渲染）。
func UsageKinds() []string {
	return []string{"stats", "models", "apikeys", "members", "detail"}
}

// Usage 查询某个用量维度，原样返回 result（各维度结构差异较大）。
func (c *Client) Usage(ctx context.Context, kind string, extra url.Values) (json.RawMessage, error) {
	if !c.Configured() {
		return nil, fmt.Errorf("未配置组织 id 或会话凭据")
	}
	path, ok := usagePaths[kind]
	if !ok {
		return nil, fmt.Errorf("未知用量维度 %q", kind)
	}
	q := url.Values{"orgId": {c.OrgID}}
	for k, vs := range extra {
		for _, v := range vs {
			q.Add(k, v)
		}
	}
	return c.Fetch(ctx, path, q)
}

// ---------------------------------------------------------------- Coding Plan

// PlanAccount Coding Plan 账户（套餐内 credits 口径，与账户余额是两回事）。
type PlanAccount struct {
	AccountID     int64   `json:"account_id"`
	PlanCode      string  `json:"plan_code"`
	QuotaCredits  float64 `json:"quota_credits"`
	RemainCredits float64 `json:"remain_credits"`
	PeriodStart   string  `json:"period_start"`
	PeriodEnd     string  `json:"period_end"`
	Status        string  `json:"status"`
	AutoRenew     bool    `json:"auto_renew"`
	RemainDays    int     `json:"remain_days"`
}

// PlanRewards 新用户奖励进度（注册礼 + 每日登录）。
type PlanRewards struct {
	Eligible          bool    `json:"eligible"`
	SignupGiftCredits float64 `json:"signup_gift_credits"`
	ReceivedDays      int     `json:"received_days"`
	TotalDays         int     `json:"total_days"`
	TodayRewarded     bool    `json:"today_rewarded"`
	PoolRemainCredits float64 `json:"pool_remain_credits"`
	PoolEndDate       string  `json:"pool_end_date"`
}

// PlanAccount 查询 Coding Plan 账户。
func (c *Client) PlanAccount(ctx context.Context) (*PlanAccount, error) {
	raw, err := c.Fetch(ctx, "/api/orgs/"+c.OrgID+"/token-plan/account", nil)
	if err != nil {
		return nil, err
	}
	var r struct {
		AccountID     int64   `json:"accountId"`
		PlanCode      string  `json:"planCode"`
		QuotaCredits  float64 `json:"quotaCredits"`
		RemainCredits float64 `json:"remainCredits"`
		PeriodStart   string  `json:"periodStart"`
		PeriodEnd     string  `json:"periodEnd"`
		Status        string  `json:"status"`
		AutoRenew     bool    `json:"autoRenew"`
		RemainDays    int     `json:"remainDays"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, err
	}
	return &PlanAccount{
		AccountID: r.AccountID, PlanCode: r.PlanCode,
		QuotaCredits: r.QuotaCredits, RemainCredits: r.RemainCredits,
		PeriodStart: r.PeriodStart, PeriodEnd: r.PeriodEnd,
		Status: r.Status, AutoRenew: r.AutoRenew, RemainDays: r.RemainDays,
	}, nil
}

// PlanRewards 查询奖励进度。
func (c *Client) PlanRewards(ctx context.Context) (*PlanRewards, error) {
	raw, err := c.Fetch(ctx, "/api/orgs/"+c.OrgID+"/token-plan/rewards", nil)
	if err != nil {
		return nil, err
	}
	var r struct {
		Eligible          bool    `json:"eligible"`
		SignupGiftCredits float64 `json:"signupGiftCredits"`
		ReceivedDays      int     `json:"receivedDays"`
		TotalDays         int     `json:"totalDays"`
		TodayRewarded     bool    `json:"todayRewarded"`
		PoolRemainCredits float64 `json:"poolRemainCredits"`
		PoolEndDate       string  `json:"poolEndDate"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, err
	}
	return &PlanRewards{
		Eligible: r.Eligible, SignupGiftCredits: r.SignupGiftCredits,
		ReceivedDays: r.ReceivedDays, TotalDays: r.TotalDays,
		TodayRewarded: r.TodayRewarded, PoolRemainCredits: r.PoolRemainCredits,
		PoolEndDate: r.PoolEndDate,
	}, nil
}

// PlanRaw 查询原始结构（packs / plans / usage-daily 差异大，原样交给前端）。
func (c *Client) PlanRaw(ctx context.Context, what string) (json.RawMessage, error) {
	paths := map[string]string{
		"packs": "/api/orgs/" + c.OrgID + "/token-plan/packs",
		"plans": "/api/orgs/" + c.OrgID + "/token-plan/plans",
		"usage": "/api/orgs/" + c.OrgID + "/token-plan/usage/daily",
	}
	p, ok := paths[what]
	if !ok {
		return nil, fmt.Errorf("未知套餐维度 %q", what)
	}
	return c.Fetch(ctx, p, nil)
}

// PlanKey 套餐内的一把密钥（apiKey 为掩码，明文需控制台重新验证身份后查看）。
type PlanKey struct {
	APIKeyID     int64  `json:"api_key_id"`
	MaskedKey    string `json:"masked_key"`
	PlanCode     string `json:"plan_code"`
	LastUsedTime string `json:"last_used_time"`
}

// PlanKeys 列出套餐密钥。上游对明文另设 SUDO 二次验证，此处只能拿到掩码。
func (c *Client) PlanKeys(ctx context.Context) ([]PlanKey, error) {
	raw, err := c.Fetch(ctx, "/api/orgs/"+c.OrgID+"/token-plan/keys", nil)
	if err != nil {
		return nil, err
	}
	var r struct {
		APIKeyID     int64  `json:"apiKeyId"`
		APIKey       string `json:"apiKey"`
		PlanCode     string `json:"planCode"`
		LastUsedTime string `json:"lastUsedTime"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		// 可能是数组形态
		var arr []struct {
			APIKeyID     int64  `json:"apiKeyId"`
			APIKey       string `json:"apiKey"`
			PlanCode     string `json:"planCode"`
			LastUsedTime string `json:"lastUsedTime"`
		}
		if err2 := json.Unmarshal(raw, &arr); err2 != nil {
			return nil, err
		}
		out := make([]PlanKey, 0, len(arr))
		for _, x := range arr {
			out = append(out, PlanKey{x.APIKeyID, x.APIKey, x.PlanCode, x.LastUsedTime})
		}
		return out, nil
	}
	return []PlanKey{{r.APIKeyID, r.APIKey, r.PlanCode, r.LastUsedTime}}, nil
}
