// Package pool 实现多密钥账号池：单一状态机（健康 / 冷却 / 熔断 / 降级 /
// 模型授权台账）+ 在途租约 + 加权挑选 + 状态落盘。
//
// 设计要点：
//   - 授权是「账号 × 模型」二维矩阵（stkp 密钥的套餐只开通部分模型），
//     因此 ModelBlocked 是一等公民：选号阶段就按模型过滤，绝不把注定 403
//     的请求发到上游。
//   - 错误不等于账号故障：401 才判死，403 模型未开通只打台账，400 不罚号。
package pool

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"
)

// 策略
const (
	WeightedRandom    = "weighted_random"
	RoundRobin        = "round_robin"
	SequentialExhaust = "sequential_exhaust"
)

// 冷却种类
const (
	CoolHard     = "hard_credit"
	CoolBalance  = "balance"
	CoolSoft     = "soft_rate"
	CoolNotFound = "not_found"
)

// 密钥类型。三者协议一致（都是 Bearer 调同一网关），差异在计费口径：
//   - cp      ：stkp- 订阅密钥（College Plan），额度按日重置
//   - project ：3ae_ 项目级 API Key，按量余额
//   - payg    ：无前缀的服务级/旧式密钥，按量余额
//
// 402 的冷却语义因此不同：套餐额度等次日，余额充值即恢复。
const (
	KindCP      = "cp"
	KindProject = "project"
	KindPayg    = "payg"
)

// KindOf 按密钥形态推断类型；无法识别时按按量处理（冷却更保守）。
func KindOf(apiKey string) string {
	switch {
	case strings.HasPrefix(apiKey, "stkp-"):
		return KindCP
	case strings.HasPrefix(apiKey, "3ae_"):
		return KindProject
	default:
		return KindPayg
	}
}

// 错误种类（上游响应归类）
const (
	KindCredsDead       = "creds_dead"
	KindHardCredit      = "hard_credit"
	KindModelNotEntitel = "model_not_entitled"
	KindForbidden       = "forbidden"
	KindSoftRate        = "soft_rate"
	KindNotFound        = "not_found"
	KindBadRequest      = "bad_request"
	KindServer          = "server"
	KindUnknown         = "unknown"
)

const (
	// minPickGap 同一账号两次被选中的最小间隔，防并发撞号。
	minPickGap = 50 * time.Millisecond
	// topN 加权随机的短名单长度。
	topN = 5
	// dayStartHour 硬冷却对齐到次日该点。
	dayStartHour = 4
)

// Account 一把上游密钥及其运行时状态。
type Account struct {
	ID string `json:"id"`
	// APIKey 明文只存在于内存；落盘时若配置了 StateKey 则改写为 APIKeyEnc。
	APIKey string `json:"api_key,omitempty"`
	// APIKeyEnc 是 AES-256-GCM 密文（base64）。与 APIKey 互斥。
	APIKeyEnc   string  `json:"api_key_enc,omitempty"`
	Label       string  `json:"label"`
	Enabled     bool    `json:"enabled"`
	WeightScale float64 `json:"weight_scale"`
	MaxInFlight int     `json:"max_in_flight"`

	// BaseURL 该账号专属的上游基址；空 = 用全局 SOPHTEAM_UPSTREAM。
	// 两个门牌（api.sophnet.com / www.sophnet.com/api/open-apis）等价，可按号分流。
	BaseURL string `json:"base_url,omitempty"`
	// Kind 密钥类型（cp / project / payg）；空 = 按密钥形态推断。
	Kind string `json:"kind,omitempty"`

	CooldownUntil  time.Time `json:"cooldown_until,omitempty"`
	CooldownKind   string    `json:"cooldown_kind,omitempty"`
	CooldownReason string    `json:"cooldown_reason,omitempty"`
	BreakerUntil   time.Time `json:"breaker_until,omitempty"`
	BreakerFails   int       `json:"breaker_fails,omitempty"`
	DegradeUntil   time.Time `json:"degrade_until,omitempty"`
	DegradeFails   int       `json:"degrade_fails,omitempty"`

	// ModelBlocked：该模型在此账号上「无权限」，until 之前不再尝试。
	ModelBlocked map[string]time.Time `json:"model_blocked,omitempty"`
	// ModelOK：最近一次成功调用的时间，用于授权矩阵展示。
	ModelOK map[string]time.Time `json:"model_ok,omitempty"`

	Requests         int64     `json:"requests"`
	Errors           int64     `json:"errors"`
	PromptTokens     int64     `json:"prompt_tokens"`
	CompletionTokens int64     `json:"completion_tokens"`
	TotalTokens      int64     `json:"total_tokens"`
	LastError        string    `json:"last_error,omitempty"`
	LastErrorAt      time.Time `json:"last_error_at,omitempty"`
	CreatedAt        time.Time `json:"created_at"`

	// InFlight 在途计数（不落盘：重启后没有真实在途）。
	InFlight int `json:"-"`
	// LastUsed / UsedSeq 参与权重与防撞号，需跨重启保留。
	LastUsed time.Time `json:"last_used,omitempty"`
	UsedSeq  uint64    `json:"used_seq,omitempty"`
}

// NewAccount 构造账号并补齐默认值。
func NewAccount(apiKey, label string, maxInFlight int) *Account {
	if label == "" {
		label = IDFor(apiKey)[:6]
	}
	if maxInFlight <= 0 {
		maxInFlight = 8
	}
	return &Account{
		ID:           IDFor(apiKey),
		APIKey:       apiKey,
		Label:        label,
		Enabled:      true,
		WeightScale:  1,
		MaxInFlight:  maxInFlight,
		ModelBlocked: map[string]time.Time{},
		ModelOK:      map[string]time.Time{},
		CreatedAt:    time.Now(),
	}
}

// IDFor 由密钥派生稳定 id（不可逆），避免在 id 中暴露密钥。
func IDFor(apiKey string) string {
	sum := sha256.Sum256([]byte(apiKey))
	return hex.EncodeToString(sum[:])[:12]
}

// KindOrDefault 显式设置的 Kind 优先，否则按密钥形态推断。
func (a *Account) KindOrDefault() string {
	if a.Kind != "" {
		return a.Kind
	}
	return KindOf(a.APIKey)
}

// Base 返回该账号实际使用的上游基址；未单独配置时回落全局。
func (a *Account) Base(global string) string {
	if b := strings.TrimSpace(a.BaseURL); b != "" {
		return strings.TrimRight(b, "/")
	}
	return strings.TrimRight(global, "/")
}

// Healthy 账号级健康：启用、未冷却、未熔断、未降级。
func (a *Account) Healthy(now time.Time) bool {
	if !a.Enabled {
		return false
	}
	if now.Before(a.CooldownUntil) || now.Before(a.BreakerUntil) || now.Before(a.DegradeUntil) {
		return false
	}
	return true
}

// HealthyForModel 叠加模型授权台账。
func (a *Account) HealthyForModel(now time.Time, model string) bool {
	if model != "" {
		if until, ok := a.ModelBlocked[model]; ok && now.Before(until) {
			return false
		}
	}
	return a.Healthy(now)
}

// InFlightFull 在途是否已满（MaxInFlight<=0 表示不限）。
func (a *Account) InFlightFull() bool {
	return a.MaxInFlight > 0 && a.InFlight >= a.MaxInFlight
}

// MaskedKey 面板展示用，永不返回完整密钥。
func (a *Account) MaskedKey() string {
	k := a.APIKey
	if len(k) <= 12 {
		if len(k) <= 4 {
			return "***"
		}
		return k[:4] + "***"
	}
	return k[:8] + "***" + k[len(k)-4:]
}

// View 对外暴露的脱敏视图。
type AccountView struct {
	ID             string            `json:"id"`
	Label          string            `json:"label"`
	Key            string            `json:"key"`
	Kind           string            `json:"kind"`
	BaseURL        string            `json:"base_url"`
	Enabled        bool              `json:"enabled"`
	WeightScale    float64           `json:"weight_scale"`
	MaxInFlight    int               `json:"max_in_flight"`
	Healthy        bool              `json:"healthy"`
	InFlight       int               `json:"in_flight"`
	Cooling        bool              `json:"cooling"`
	CooldownUntil  *time.Time        `json:"cooldown_until"`
	CooldownKind   string            `json:"cooldown_kind"`
	CooldownReason string            `json:"cooldown_reason"`
	Breaker        bool              `json:"breaker"`
	BreakerFails   int               `json:"breaker_fails"`
	Degraded       bool              `json:"degraded"`
	DegradeFails   int               `json:"degrade_fails"`
	ModelBlocked   map[string]string `json:"model_blocked"`
	ModelOK        map[string]string `json:"model_ok"`
	Requests       int64             `json:"requests"`
	Errors         int64             `json:"errors"`
	TotalTokens    int64             `json:"total_tokens"`
	LastError      string            `json:"last_error"`
	CreatedAt      time.Time         `json:"created_at"`
}

// View 生成脱敏视图。
func (a *Account) View(now time.Time) AccountView {
	blocked := map[string]string{}
	for m, t := range a.ModelBlocked {
		if now.Before(t) {
			blocked[m] = t.UTC().Format(time.RFC3339)
		}
	}
	ok := map[string]string{}
	for m, t := range a.ModelOK {
		ok[m] = t.UTC().Format(time.RFC3339)
	}
	var cooldownUntil *time.Time
	if !a.CooldownUntil.IsZero() {
		t := a.CooldownUntil
		cooldownUntil = &t
	}
	return AccountView{
		ID:             a.ID,
		Label:          a.Label,
		Key:            a.MaskedKey(),
		Kind:           a.KindOrDefault(),
		BaseURL:        a.BaseURL,
		Enabled:        a.Enabled,
		WeightScale:    a.WeightScale,
		MaxInFlight:    a.MaxInFlight,
		Healthy:        a.Healthy(now),
		InFlight:       a.InFlight,
		Cooling:        now.Before(a.CooldownUntil),
		CooldownUntil:  cooldownUntil,
		CooldownKind:   a.CooldownKind,
		CooldownReason: a.CooldownReason,
		Breaker:        now.Before(a.BreakerUntil),
		BreakerFails:   a.BreakerFails,
		Degraded:       now.Before(a.DegradeUntil),
		DegradeFails:   a.DegradeFails,
		ModelBlocked:   blocked,
		ModelOK:        ok,
		Requests:       a.Requests,
		Errors:         a.Errors,
		TotalTokens:    a.TotalTokens,
		LastError:      a.LastError,
		CreatedAt:      a.CreatedAt,
	}
}

// Classify 把上游响应归到有限错误种类。口径按 SophNet 定制。
func Classify(status int, body string) string {
	lower := strings.ToLower(body)
	switch {
	case status == 401:
		return KindCredsDead
	case status == 402:
		return KindHardCredit
	case status == 403:
		if strings.Contains(lower, "model_not_in_token_plan") || strings.Contains(body, "未纳入 Token Plan") {
			return KindModelNotEntitel
		}
		return KindForbidden
	case status == 429:
		return KindSoftRate
	case status == 404:
		return KindNotFound
	case status == 400:
		return KindBadRequest
	case status >= 500:
		return KindServer
	default:
		return KindUnknown
	}
}
