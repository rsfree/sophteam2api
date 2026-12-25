// Package codepool 多账号 Code 池：把多份 SophCode(SAT) 设备凭证放进一个池，
// /code 与 /code/v1 每次请求按序选一个可用账号；遇到 401/402/quota_exhausted 等
// 失败标记冷却并自动换下一个。
//
// 与号池（internal/pool）的区别：号池里是 stkp/按量 API Key（/v1 用），
// Code 池里是「设备授权 → 租约 → SAT」凭证（/code 用），两套账互不通用。
//
// 第 0 个账号是"主账号"：直接包住现有的 *sat.Service（data/sat.json），
// 面板「SAT 通道」页的授权/续期照旧作用于它；新增账号各自一份 state 文件
// data/code-<id>.json，索引存 data/code-accounts.json。
package codepool

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	mrand "math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rsfree/sophteam2api/internal/sat"
)

// Provider 是被池管理的 SAT 服务（*sat.Service 或测试替身）。
type Provider interface {
	LoggedIn() bool
	SAT(ctx context.Context) (string, error)
	SATExpiring(ctx context.Context) (string, int64, error)
	Status() map[string]any
}

// Account 池内账号。
type Account struct {
	ID            string
	Label         string
	Enabled       bool
	Primary       bool
	CreatedAt     time.Time
	LastUsedAt    time.Time
	Requests      int64
	Errors        int64
	CooldownUntil time.Time
	LastError     string
	// FailStreak 连续取 SAT 失败次数（成功即清零）。调度用它排序：0 = 干净号
	// （从未失败或已恢复）排最前，连败号（冷却到期后的死号）排到干净号之后，
	// 避免死号一过冷却就插队到窗口最前被反复探测。同时用作指数退避的指数。
	FailStreak int

	svc Provider
	// 仅非主账号持久化到索引
	stateFile string
	// savedAt 最近一次把计数（requests / errors）与 last_ok_at 落盘的时间：
	// 成功与「冷却中的并发重复失败」路径限流落盘（最多每 countSaveInterval 写一次索引），
	// 避免每个请求都写盘；新的失败（进入冷却）与清冷却等状态变更总是立即落盘。
	savedAt time.Time
	quota   Quota
	quotaMu sync.RWMutex
	usage   *usageSnapshot // 仅驻留内存，随账号删除或重新授权失效
	// web 官网 Web 会话（authorized-token 里的 accessToken / refreshToken），只用于额度快照
	// 的自动刷新（面板「额度 / 预付余额」列），与 Code 通道取 SAT 的 code 凭证是两套。
	// 由 p.mu 保护（读写都在持锁路径内）。
	web WebSession
}

// WebSession 是账号的官网 Web 会话（authorized-token cookie 里的 accessToken / refreshToken）。
// 它与 Code 通道取 SAT 用的 code 凭证（code-<id>.json 里的 access_token / refresh_token）是两套：
// 这里仅用于查额度快照（面板「额度 / 预付余额」列的来源），与 SAT 鉴权无关。
//
// refreshToken 一次性轮换：刷新成功后旧值立即失效，调用方拿到新值必须马上写回
// （SetWebSession 会落盘 code-accounts.json）。
type WebSession struct {
	AccessToken  string `json:"access_token,omitempty"`
	RefreshToken string `json:"refresh_token,omitempty"`
	// ExpiresAt access token 过期时间（RFC3339；authorized-token cookie 里 expires 是毫秒时间戳）。
	ExpiresAt string `json:"expires_at,omitempty"`
	// UpdatedAt 最近一次成功刷新 / 手动写入的时间（自动刷新按它算间隔）。
	UpdatedAt string `json:"updated_at,omitempty"`
	// Error / ErrorAt 最近一次刷新或查额度失败（成功即清空）。
	Error   string `json:"error,omitempty"`
	ErrorAt string `json:"error_at,omitempty"`
	// Disabled refreshToken 已被上游拒绝（401/403），不再自动重试；重新粘贴 Web 会话后清除。
	Disabled bool `json:"disabled,omitempty"`
}

// Quota 来自 Web 会话的额度快照。/me 调用次数单独缓存在内存中。
//
// Prepaid 是租约准入实际看的口径：充值余额 + 赠送余额（= 可用余额扣掉信控额度，
// 不含欠费）。租约 POST /runtime/leases 只认它，Prepaid<=0 恒 402 quota_exhausted；
// 用指针区分「旧快照没有该字段（未知）」与「已知为 0」。
type Quota struct {
	PlanCode      string   `json:"plan_code,omitempty"`
	QuotaCredits  float64  `json:"quota_credits,omitempty"`
	RemainCredits float64  `json:"remain_credits,omitempty"`
	Balance       float64  `json:"balance,omitempty"`
	Gift          float64  `json:"gift,omitempty"`
	Prepaid       *float64 `json:"prepaid,omitempty"`
	CreditLimit   float64  `json:"credit_limit,omitempty"`
	Debt          float64  `json:"debt,omitempty"`
	QuotaAt       string   `json:"quota_at,omitempty"`
	UserID        string   `json:"user_id,omitempty"`
	OrgID         string   `json:"org_id,omitempty"`
}

// 选号模式（SOPHTEAM_CODEPOOL_MODE / 面板「调度」）。
const (
	// ScheduleFill 紧着刷：总是选调度窗口里最靠前的可用账号，直到它取 SAT 失败
	// （402 冷却）才换下一个；新会话也落到同一个号上，一个号刷完再开下一个。
	ScheduleFill = "fill"
	// ScheduleRoundRobin 在调度窗口内按游标轮询（旧行为）。
	ScheduleRoundRobin = "rr"
)

// Pool Code 池。
type Pool struct {
	mu        sync.Mutex
	dir       string
	tpl       sat.Config
	accounts  []*Account
	cursor    int
	logf      func(string, ...any)
	events    []Event
	lastPick  Event
	lastOK    Event
	usageGate chan struct{}
	// cooldownExhausted 是取 SAT 返回 402 quota_exhausted 后的冷却时长。
	// 该错误表示账号「预付余额（赠送+充值）为 0」，不是瞬时限流：充值/赠金到账前
	// 反复重试必然继续 402。若冷却很短，轮询会在每次到期后把全池死号挨个试一遍
	// （实测 102 个死号 ×0.3s ≈ 30s，首个请求/目录握手被拖到超时）。
	cooldownExhausted time.Duration
	// cooldownMax 指数退避的冷却上限（默认 24h）。
	cooldownMax time.Duration
	// schedMode / schedBatch：选号调度。schedBatch 是调度窗口大小——只有排序后
	// 最靠前的 schedBatch 个可用账号参与调度（「开启」），其余账号休眠不接流量；
	// 窗口内的号被耗尽（402 冷却）后，后面的号自动补进窗口。
	// 排序见 schedWindowLocked（连败次数 → 预付余额 → 池内顺序）。
	// fill 模式下窗口内只打第 1 个；rr 模式下窗口内轮询。
	schedMode  string
	schedBatch int
}

// defaultCooldownExhausted 是 402 quota_exhausted 的默认冷却时长（可用
// SetCooldownExhausted / SOPHTEAM_CODEPOOL_COOLDOWN_EXHAUSTED 覆盖）。
const defaultCooldownExhausted = 6 * time.Hour

// defaultCooldownMax 是指数退避的冷却上限（SOPHTEAM_CODEPOOL_COOLDOWN_MAX）。
const defaultCooldownMax = 24 * time.Hour

// countSaveInterval 成功计数（requests / errors、last_ok_at）的落盘节流间隔：
// 重启后最多丢最后 ~30 秒的成功计数，避免每个请求都重写索引文件。
const countSaveInterval = 30 * time.Second

// 401 与其它错误的退避基数 / 上限。
const (
	cooldownBase401   = 60 * time.Second
	cooldownMax401    = 15 * time.Minute
	cooldownBaseOther = 30 * time.Second
	cooldownMaxOther  = 10 * time.Minute
)

// Event Code 池动态（选号 / 成功 / 失败冷却 / 启停 / 增删），环形保留最近 200 条。
type Event struct {
	At           time.Time `json:"at"`
	AccountID    string    `json:"account_id,omitempty"`
	AccountLabel string    `json:"account_label,omitempty"`
	Level        string    `json:"level"` // info | warn | error
	Kind         string    `json:"kind"`  // pick / ok / switch / fail / exhausted / reset / toggle / add / remove / schedule / keepalive
	Message      string    `json:"message"`
}

const maxEvents = 200

func (p *Pool) record(level, kind string, a *Account, msg string) {
	ev := Event{At: time.Now(), Level: level, Kind: kind, Message: msg}
	if a != nil {
		ev.AccountID, ev.AccountLabel = a.ID, a.Label
	}
	// 即使 rr 每次命中不同账号，最近选号和成功也只各占一个位置。
	switch kind {
	case "pick":
		p.lastPick = ev
		return
	case "ok":
		p.lastOK = ev
		return
	case "exhausted":
		if n := len(p.events); n > 0 && p.events[n-1].Kind == kind {
			p.events[n-1].At = ev.At
			return
		}
	}
	if len(p.events) >= maxEvents {
		p.events = append(p.events[1:], ev)
		return
	}
	p.events = append(p.events, ev)
}

// Events 返回最近动态（时间倒序）。
func (p *Pool) Events(limit int) []Event {
	p.mu.Lock()
	defer p.mu.Unlock()
	if limit <= 0 || limit > maxEvents {
		limit = maxEvents
	}
	out := make([]Event, 0, min(limit, len(p.events))+2)
	for i := len(p.events) - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, p.events[i])
	}
	for _, ev := range []Event{p.lastPick, p.lastOK} {
		if !ev.At.IsZero() {
			i := sort.Search(len(out), func(i int) bool { return out[i].At.Before(ev.At) })
			out = slices.Insert(out, i, ev)
		}
	}
	return out[:min(limit, len(out))]
}

// View 给面板/接口的脱敏视图。
type View struct {
	ID            string `json:"id"`
	Label         string `json:"label"`
	Enabled       bool   `json:"enabled"`
	Primary       bool   `json:"primary"`
	LoggedIn      bool   `json:"logged_in"`
	AccessExpired bool   `json:"access_expired"`
	ExpiresAt     string `json:"expires_at,omitempty"`
	HasLease      bool   `json:"has_lease"`
	Requests      int64  `json:"requests"`
	Errors        int64  `json:"errors"`
	LastUsedAt    string `json:"last_used_at,omitempty"`
	CooldownUntil string `json:"cooldown_until,omitempty"`
	Cooling       bool   `json:"cooling"`
	LastError     string `json:"last_error,omitempty"`
	FailStreak    int    `json:"fail_streak,omitempty"`
	CreatedAt     string `json:"created_at,omitempty"`
	// InWindow 当前是否在调度窗口内（= 参与选号；窗口大小见 Schedule 的 batch）。
	InWindow   bool `json:"in_window,omitempty"`
	WindowRank int  `json:"window_rank,omitempty"`
	// 额度快照 + 最近查询的调用次数
	PlanCode      string   `json:"plan_code,omitempty"`
	QuotaCredits  float64  `json:"quota_credits,omitempty"`
	RemainCredits float64  `json:"remain_credits,omitempty"`
	Balance       float64  `json:"balance,omitempty"`
	Gift          float64  `json:"gift,omitempty"`
	Prepaid       *float64 `json:"prepaid,omitempty"`
	CreditLimit   float64  `json:"credit_limit,omitempty"`
	Debt          float64  `json:"debt,omitempty"`
	QuotaAt       string   `json:"quota_at,omitempty"`
	DailyUsed     int      `json:"daily_used"`
	DailyLimit    int      `json:"daily_limit"`
	MonthlyUsed   int      `json:"monthly_used"`
	MonthlyLimit  int      `json:"monthly_limit"`
	QuotaError    string   `json:"quota_error,omitempty"`
	UsageAt       string   `json:"usage_at,omitempty"`
	UserID        string   `json:"user_id,omitempty"`
	// 官网 Web 会话（额度快照自动刷新）：WebRefresh = 已存可用的 refreshToken；
	// WebAt = 最近一次成功刷新；WebError = 最近失败原因（空 = 正常）。
	WebRefresh bool   `json:"web_refresh,omitempty"`
	WebAt      string `json:"web_at,omitempty"`
	WebError   string `json:"web_error,omitempty"`
}

type indexEntry struct {
	ID        string `json:"id"`
	Label     string `json:"label"`
	Enabled   bool   `json:"enabled"`
	CreatedAt string `json:"created_at"`
	StateFile string `json:"state_file"`
	Quota     *Quota `json:"quota,omitempty"`
	// CooldownUntil / LastError 持久化账号冷却状态：重启 / 发版后不必重新把
	// 已坐实 402 的死号挨个试一遍（冷却到期时间仍按墙钟判断）。
	CooldownUntil string `json:"cooldown_until,omitempty"`
	LastError     string `json:"last_error,omitempty"`
	// FailStreak 连败次数（指数退避 + 调度排序，见 Account.FailStreak）。
	FailStreak int `json:"fail_streak,omitempty"`
	// LastOKAt 最近一次取 SAT 成功时间（重启后恢复「最近使用」列）。
	LastOKAt string `json:"last_ok_at,omitempty"`
	// Requests / Errors 取 SAT 成功 / 失败累计次数（落盘，重启保留；
	// 正常成功路径按 countSaveInterval 节流落盘，见 Account.savedAt）。
	Requests int64 `json:"requests,omitempty"`
	Errors   int64 `json:"errors,omitempty"`
	// Web 官网 Web 会话（accessToken + refreshToken，用于自动刷新额度快照；0600 索引文件落盘）。
	Web *WebSession `json:"web,omitempty"`
}

type indexDoc struct {
	Version  int          `json:"version"`
	Accounts []indexEntry `json:"accounts"`
	// Mode / Batch 面板保存过的调度策略（有则覆盖启动 env）。
	Mode  string `json:"mode,omitempty"`
	Batch int    `json:"batch,omitempty"`
}

// New 构造。primary 为第 0 个账号（可为 nil）；tpl 用于派生新账号的 sat.Service（忽略 StatePath）。
func New(dir string, tpl sat.Config, primary Provider, primaryLabel string) *Pool {
	if primaryLabel == "" {
		primaryLabel = "主账号（SAT 通道）"
	}
	tpl.StatePath = ""
	p := &Pool{dir: dir, tpl: tpl, logf: func(string, ...any) {}, schedMode: ScheduleFill, schedBatch: 1}
	p.usageGate = make(chan struct{}, 1)
	if primary != nil {
		p.accounts = append(p.accounts, &Account{
			ID: "primary", Label: primaryLabel, Enabled: true, Primary: true,
			CreatedAt: time.Now(), svc: primary,
		})
	}
	return p
}

// SetLogf 设置日志函数。
func (p *Pool) SetLogf(f func(string, ...any)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if f != nil {
		p.logf = f
	}
}

// SetCooldownExhausted 设置 402 quota_exhausted 后的冷却时长（<=0 时用默认 6h）。
func (p *Pool) SetCooldownExhausted(d time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if d <= 0 {
		d = defaultCooldownExhausted
	}
	p.cooldownExhausted = d
}

func (p *Pool) exhaustedCooldown() time.Duration {
	if p.cooldownExhausted > 0 {
		return p.cooldownExhausted
	}
	return defaultCooldownExhausted
}

// SetCooldownMax 设置指数退避的冷却上限（<=0 时用默认 24h）。
func (p *Pool) SetCooldownMax(d time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if d <= 0 {
		d = defaultCooldownMax
	}
	p.cooldownMax = d
}

func (p *Pool) cooldownCeiling() time.Duration {
	if p.cooldownMax > 0 {
		return p.cooldownMax
	}
	return defaultCooldownMax
}

// satBackoff 计算一次失败的冷却时长与分类：base * 2^(streak-1)，封顶 cap；
// 再加 ±10% 抖动（避免同一批号同一时刻冷却到期、一起涌进窗口被同时探测）。
// streak 为连败次数（本次失败之前已连续失败的次数 + 1）。
func (p *Pool) satBackoff(err error, streak int) (d time.Duration, reason string) {
	// 真实控制面错误优先看 HTTP 状态，描述和请求 ID 可能恰好含 401/402。
	var apiErr *sat.APIError
	var status int
	if errors.As(err, &apiErr) {
		status = apiErr.Status
	} else {
		msg := strings.ToLower(err.Error())
		switch {
		case strings.Contains(msg, "quota_exhausted") || strings.Contains(msg, "402"):
			status = 402
		case strings.Contains(msg, "401") || strings.Contains(msg, "unauthorized"):
			status = 401
		}
	}
	var base, capD time.Duration
	switch status {
	case 402:
		base, capD = p.exhaustedCooldown(), p.cooldownCeiling()
		reason = "402 配额/额度耗尽（预付余额为 0，充值/赠金到账后点「清冷却」）"
	case 401:
		base, capD = cooldownBase401, cooldownMax401
		reason = "401 未授权"
	default:
		base, capD = cooldownBaseOther, cooldownMaxOther
		reason = "默认"
	}
	if streak < 1 {
		streak = 1
	}
	d = base
	for i := 1; i < streak && d < capD; i++ {
		d *= 2
	}
	if d > capD {
		d = capD
	}
	// ±10% 抖动；streak=1 也抖，避免批量号同时进冷却同时到期。
	d = time.Duration(float64(d) * (0.9 + 0.2*mrand.Float64()))
	return d, reason
}

func normalizeScheduleMode(m string) string {
	switch strings.ToLower(strings.TrimSpace(m)) {
	case ScheduleFill:
		return ScheduleFill
	case ScheduleRoundRobin:
		return ScheduleRoundRobin
	}
	return ""
}

// SetScheduleDefaults 设置进程启动时的默认调度策略（来自 env），不落盘；
// 若索引里已有面板保存过的值，Load 时会以索引为准。
func (p *Pool) SetScheduleDefaults(mode string, batch int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if m := normalizeScheduleMode(mode); m != "" {
		p.schedMode = m
	}
	if batch > 0 {
		p.schedBatch = batch
	}
}

// Schedule 返回当前调度策略（mode=fill|rr，batch=调度窗口大小）。
func (p *Pool) Schedule() (mode string, batch int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	m := p.schedMode
	if m == "" {
		m = ScheduleFill
	}
	b := p.schedBatch
	if b < 1 {
		b = 1
	}
	return m, b
}

// SetSchedule 更新调度策略并落盘（面板 PATCH /code/schedule）。
// mode 为空 / batch 为 0 表示该项不改；非法参数返回错误且不改动现状。
func (p *Pool) SetSchedule(mode string, batch int) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	nm := p.schedMode
	if strings.TrimSpace(mode) != "" {
		nm = normalizeScheduleMode(mode)
		if nm == "" {
			return fmt.Errorf("未知调度模式 %q（可选 fill / rr）", mode)
		}
	}
	if batch < 0 || batch > 100000 {
		return fmt.Errorf("batch 超出范围（1–100000）")
	}
	nb := p.schedBatch
	if batch > 0 {
		nb = batch
	}
	if nb < 1 {
		nb = 1
	}
	p.schedMode, p.schedBatch = nm, nb
	if err := p.saveLocked(); err != nil {
		return err
	}
	p.record("info", "schedule", nil, fmt.Sprintf("调度策略更新：mode=%s batch=%d", nm, nb))
	return nil
}

// prepaidSnapshot 返回账号的预付余额口径（排序与 /healthz 统计共用，避免两处口径漂移）：
//   - Prepaid != nil → 精确快照值（estimated=false）；
//   - 旧快照（无 prepaid 字段但有 QuotaAt）→ 用赠送余额近似（estimated=true，实测充值余额为 0）；
//   - 无快照 → 未知（known=false，不参与排序（排后）也不计入合计）。
func (a *Account) prepaidSnapshot() (v float64, known, estimated bool) {
	a.quotaMu.RLock()
	defer a.quotaMu.RUnlock()
	if a.quota.Prepaid != nil {
		return *a.quota.Prepaid, true, false
	}
	if a.quota.QuotaAt != "" {
		return a.quota.Gift, true, true
	}
	return 0, false, false
}

type rankedAccount struct {
	*Account
	index   int
	prepaid float64
	known   bool
}

func (a rankedAccount) less(b rankedAccount) bool {
	if a.FailStreak != b.FailStreak {
		return a.FailStreak < b.FailStreak
	}
	if a.known != b.known {
		return a.known
	}
	if a.prepaid != b.prepaid {
		return a.prepaid < b.prepaid
	}
	return a.index < b.index
}

// schedWindowLocked 按连败、预付余额、池内顺序取前 batch 个可用账号。
// 小窗口只保留前几名，避免每次取 SAT 都在池锁内全量排序、反复锁额度快照。
func (p *Pool) schedWindowLocked(now time.Time, tried map[string]bool) []rankedAccount {
	batch := max(1, p.schedBatch)
	const smallWindow = 8
	size := len(p.accounts)
	if batch <= smallWindow {
		size = min(size, batch)
	}
	win := make([]rankedAccount, 0, size)
	for i, a := range p.accounts {
		if tried[a.ID] || !a.usableLocked(now) {
			continue
		}
		c := rankedAccount{Account: a, index: i}
		c.prepaid, c.known, _ = a.prepaidSnapshot()
		if batch > smallWindow {
			win = append(win, c)
			continue
		}
		if len(win) == batch && !c.less(win[batch-1]) {
			continue
		}
		if len(win) < batch {
			win = append(win, c)
		}
		j := len(win) - 1
		for j > 0 && c.less(win[j-1]) {
			win[j] = win[j-1]
			j--
		}
		win[j] = c
	}
	if batch > smallWindow {
		sort.Slice(win, func(i, j int) bool { return win[i].less(win[j]) })
	}
	return win[:min(len(win), batch)]
}

func (p *Pool) indexPath() string { return filepath.Join(p.dir, "code-accounts.json") }

// NewService 造一个带独立 state 文件的 sat.Service（Add 前给调用方塞凭证用）。
func (p *Pool) NewService(id string) *sat.Service {
	cfg := p.tpl
	cfg.StatePath = filepath.Join(p.dir, "code-"+id+".json")
	return sat.New(cfg)
}

// NewID 生成账号 ID。
func NewID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return "cp-" + hex.EncodeToString(b)
}

// Load 载入除主账号外的持久化账号。
func (p *Pool) Load() error {
	if p.dir == "" {
		return nil
	}
	buf, err := os.ReadFile(p.indexPath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	var doc indexDoc
	if err := json.Unmarshal(buf, &doc); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, e := range doc.Accounts {
		if e.ID == "" {
			continue
		}
		if e.ID == "primary" {
			// 主账号的凭证在 sat.json（不在此索引），这里只恢复它的调度状态
			// （启停 / 冷却 / 连败 / 最近成功）：否则每次重启主账号被禁用状态丢失（回到启用）、
			// 也会被当成干净号先探一次 402。
			if len(p.accounts) > 0 && p.accounts[0].Primary {
				a := p.accounts[0]
				a.Enabled = e.Enabled
				if e.Quota != nil {
					a.quotaMu.Lock()
					a.quota = *e.Quota
					a.quotaMu.Unlock()
				}
				if e.CooldownUntil != "" {
					if t, err := time.Parse(time.RFC3339, e.CooldownUntil); err == nil {
						a.CooldownUntil = t
					}
				}
				a.LastError = e.LastError
				a.FailStreak = e.FailStreak
				a.Requests = e.Requests
				a.Errors = e.Errors
				if e.LastOKAt != "" {
					if t, err := time.Parse(time.RFC3339, e.LastOKAt); err == nil {
						a.LastUsedAt = t
						a.savedAt = t
					}
				}
				if e.Web != nil {
					a.web = *e.Web
				}
			}
			continue
		}
		file := e.StateFile
		if file == "" {
			file = "code-" + e.ID + ".json"
		}
		cfg := p.tpl
		cfg.StatePath = filepath.Join(p.dir, file)
		svc := sat.New(cfg)
		if err := svc.Load(); err != nil {
			p.logf("[codepool] 载入账号 %s 失败: %v", e.ID, err)
		}
		created, _ := time.Parse(time.RFC3339, e.CreatedAt)
		acct := &Account{
			ID: e.ID, Label: e.Label, Enabled: e.Enabled, CreatedAt: created,
			svc: svc, stateFile: file,
		}
		if e.Quota != nil {
			acct.quota = *e.Quota
		}
		if e.CooldownUntil != "" {
			if t, err := time.Parse(time.RFC3339, e.CooldownUntil); err == nil {
				acct.CooldownUntil = t
			}
		}
		acct.LastError = e.LastError
		acct.FailStreak = e.FailStreak
		acct.Requests = e.Requests
		acct.Errors = e.Errors
		if e.LastOKAt != "" {
			if t, err := time.Parse(time.RFC3339, e.LastOKAt); err == nil {
				acct.LastUsedAt = t
				acct.savedAt = t
			}
		}
		if e.Web != nil {
			acct.web = *e.Web
		}
		p.accounts = append(p.accounts, acct)
	}
	// 面板保存过的调度策略覆盖启动 env 默认值。
	if m := normalizeScheduleMode(doc.Mode); m != "" {
		p.schedMode = m
	}
	if doc.Batch > 0 {
		p.schedBatch = doc.Batch
	}
	return nil
}

func (p *Pool) saveLocked() error {
	if p.dir == "" {
		return nil
	}
	doc := indexDoc{Version: 1, Mode: p.schedMode, Batch: p.schedBatch}
	for _, a := range p.accounts {
		a.quotaMu.RLock()
		qv := a.quota
		a.quotaMu.RUnlock()
		var qp *Quota
		if qv.QuotaAt != "" || qv.PlanCode != "" || qv.Balance > 0 || qv.UserID != "" || qv.Prepaid != nil {
			qp = &qv
		}
		cd := ""
		if !a.CooldownUntil.IsZero() && a.CooldownUntil.After(time.Now()) {
			cd = a.CooldownUntil.Format(time.RFC3339)
		}
		okAt := ""
		if !a.LastUsedAt.IsZero() {
			okAt = a.LastUsedAt.Format(time.RFC3339)
		}
		var wp *WebSession
		if a.web.AccessToken != "" || a.web.RefreshToken != "" || a.web.Error != "" {
			wv := a.web
			wp = &wv
		}
		doc.Accounts = append(doc.Accounts, indexEntry{
			ID: a.ID, Label: a.Label, Enabled: a.Enabled,
			CreatedAt: a.CreatedAt.Format(time.RFC3339), StateFile: a.stateFile, Quota: qp,
			CooldownUntil: cd, LastError: a.LastError,
			FailStreak: a.FailStreak, LastOKAt: okAt,
			Requests: a.Requests, Errors: a.Errors, Web: wp,
		})
	}
	buf, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	_ = os.MkdirAll(p.dir, 0o750)
	return os.WriteFile(p.indexPath(), append(buf, '\n'), 0o600)
}

// Add 新增一个账号（svc 应已通过 ImportDeviceTokens 写入了凭证）。
func (p *Pool) Add(label string, svc Provider) (*View, error) {
	if svc == nil {
		return nil, fmt.Errorf("codepool: svc 为空")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	id := NewID()
	file := ""
	if rs, ok := svc.(*sat.Service); ok && p.dir != "" {
		file = "code-" + id + ".json"
		// 把 state 落盘到独立文件：先让调用方用的 sat.Service 指向它
		rs.SetStatePath(filepath.Join(p.dir, file))
		_ = rs.Save()
	}
	a := &Account{ID: id, Label: strings.TrimSpace(label), Enabled: true, CreatedAt: time.Now(), svc: svc, stateFile: file}
	p.accounts = append(p.accounts, a)
	if err := p.saveLocked(); err != nil {
		return nil, err
	}
	p.record("info", "add", a, "账号加入 Code 池（"+a.ID+"）")
	v := p.viewOf(a, time.Now())
	return &v, nil
}

// AddNew 新建账号：生成 ID、建独立 state 的 sat.Service，并用 seed 灌入凭证（如设备授权 token）。
func (p *Pool) AddNew(label string, seed func(*sat.Service) error) (*View, error) {
	id := NewID()
	// 模板里放一份可用的 sat.Config（来自主账号构造时的 tpl），复制 StatePath。
	cfg := p.tpl
	file := ""
	if p.dir != "" {
		file = "code-" + id + ".json"
		cfg.StatePath = filepath.Join(p.dir, file)
	}
	svc := sat.New(cfg)
	if seed != nil {
		if err := seed(svc); err != nil {
			return nil, err
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	a := &Account{ID: id, Label: strings.TrimSpace(label), Enabled: true, CreatedAt: time.Now(), svc: svc, stateFile: file}
	p.accounts = append(p.accounts, a)
	if err := p.saveLocked(); err != nil {
		return nil, err
	}
	p.record("info", "add", a, "账号加入 Code 池（"+a.ID+"）")
	v := p.viewOf(a, time.Now())
	return &v, nil
}

// FindByUserID 按账号的 Web userId（JWT sub）找账号 ID；找不到返回空串。
func (p *Pool) FindByUserID(uid string) string {
	if uid == "" {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, a := range p.accounts {
		a.quotaMu.RLock()
		u := a.quota.UserID
		a.quotaMu.RUnlock()
		if u == "" && a.svc != nil {
			if up, ok := a.svc.(interface{ UserID() string }); ok {
				u = up.UserID()
			}
		}
		if u != "" && u == uid {
			return a.ID
		}
	}
	return ""
}

// Remove 删除账号（主账号不可删）。
func (p *Pool) Remove(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, a := range p.accounts {
		if a.ID == id && !a.Primary {
			if a.stateFile != "" && p.dir != "" {
				if svc, ok := a.svc.(*sat.Service); ok {
					svc.SetStatePath("")
				}
				_ = os.Remove(filepath.Join(p.dir, a.stateFile))
			}
			a.Enabled = false
			p.record("info", "remove", a, "账号从 Code 池移除")
			p.accounts = slices.Delete(p.accounts, i, i+1)
			_ = p.saveLocked()
			return true
		}
	}
	return false
}

// SetEnabled 启停。
func (p *Pool) SetEnabled(id string, on bool) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, a := range p.accounts {
		if a.ID == id {
			a.Enabled = on
			msg := "账号已禁用"
			if on {
				msg = "账号已启用"
			}
			p.record("info", "toggle", a, msg)
			_ = p.saveLocked()
			return true
		}
	}
	return false
}

// SetLabel 改名。
func (p *Pool) SetLabel(id, label string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, a := range p.accounts {
		if a.ID == id {
			a.Label = strings.TrimSpace(label)
			_ = p.saveLocked()
			return true
		}
	}
	return false
}

// ResetCooldown 清冷却与错误。
func (p *Pool) ResetCooldown(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, a := range p.accounts {
		if a.ID == id {
			a.CooldownUntil = time.Time{}
			a.LastError = ""
			a.FailStreak = 0
			p.record("info", "reset", a, "已清冷却与最近错误（连败计数归零）")
			_ = p.saveLocked()
			return true
		}
	}
	return false
}

// ResetAllCooldowns 清空全部账号的冷却与最近错误（充值 / 赠金到账后批量解除 402 冷却用）。
// 返回被清除的账号数。
func (p *Pool) ResetAllCooldowns() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, a := range p.accounts {
		if !a.CooldownUntil.IsZero() || a.LastError != "" || a.FailStreak != 0 {
			n++
		}
		a.CooldownUntil = time.Time{}
		a.LastError = ""
		a.FailStreak = 0
	}
	p.record("info", "reset", nil, fmt.Sprintf("已清全部冷却与最近错误、连败计数归零（%d 个账号）", n))
	_ = p.saveLocked()
	return n
}

// SetQuota 记录账号的额度快照（加账号时用 Web 会话查到后写入）。
func (p *Pool) SetQuota(id string, q Quota) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, a := range p.accounts {
		if a.ID == id {
			if q.QuotaAt == "" {
				q.QuotaAt = time.Now().Format(time.RFC3339)
			}
			a.quotaMu.Lock()
			if q.UserID == "" {
				q.UserID = a.quota.UserID
			}
			if q.OrgID == "" {
				q.OrgID = a.quota.OrgID
			}
			if q.Prepaid != nil {
				q.Prepaid = new(*q.Prepaid)
			}
			a.quota = q
			a.quotaMu.Unlock()
			_ = p.saveLocked()
			return true
		}
	}
	return false
}

func (p *Pool) viewOf(a *Account, now time.Time) View {
	v := View{
		ID: a.ID, Label: a.Label, Enabled: a.Enabled, Primary: a.Primary,
		Requests: a.Requests, Errors: a.Errors, LastError: a.LastError,
		FailStreak: a.FailStreak,
		Cooling:    now.Before(a.CooldownUntil),
	}
	if !a.CreatedAt.IsZero() {
		v.CreatedAt = a.CreatedAt.Format(time.RFC3339)
	}
	if !a.LastUsedAt.IsZero() {
		v.LastUsedAt = a.LastUsedAt.Format(time.RFC3339)
	}
	if v.Cooling {
		v.CooldownUntil = a.CooldownUntil.Format(time.RFC3339)
	}
	a.quotaMu.RLock()
	q := a.quota
	a.quotaMu.RUnlock()
	v.PlanCode, v.QuotaCredits, v.RemainCredits, v.Balance, v.Gift, v.QuotaAt = q.PlanCode, q.QuotaCredits, q.RemainCredits, q.Balance, q.Gift, q.QuotaAt
	v.CreditLimit, v.Debt = q.CreditLimit, q.Debt
	if q.Prepaid != nil {
		v.Prepaid = new(*q.Prepaid)
	}
	if u := a.usage; u != nil && !u.at.IsZero() {
		v.UsageAt, v.QuotaError = u.at.Format(time.RFC3339), u.err
		v.DailyUsed, v.DailyLimit = u.dailyUsed, u.dailyLimit
		v.MonthlyUsed, v.MonthlyLimit = u.monthlyUsed, u.monthlyLimit
	}
	v.UserID = q.UserID
	if v.UserID == "" && a.svc != nil {
		if up, ok := a.svc.(interface{ UserID() string }); ok {
			v.UserID = up.UserID()
		}
	}
	if a.web.RefreshToken != "" && !a.web.Disabled {
		v.WebRefresh = true
		v.WebAt = a.web.UpdatedAt
	}
	v.WebError = a.web.Error
	if a.svc != nil {
		st := a.svc.Status()
		v.LoggedIn = a.svc.LoggedIn()
		if b, ok := st["access_token_expired"].(bool); ok {
			v.AccessExpired = b
		}
		if s, ok := st["access_token_expires_at"].(string); ok {
			v.ExpiresAt = s
		}
		if m, ok := st["lease"].(map[string]any); ok && len(m) > 0 {
			v.HasLease = true
		}
	}
	return v
}

// WebSession 返回账号当前的官网 Web 会话（副本）。ok=false 表示账号不存在。
func (p *Pool) WebSession(id string) (WebSession, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, a := range p.accounts {
		if a.ID == id {
			return a.web, true
		}
	}
	return WebSession{}, false
}

// SetWebSession 写入账号的官网 Web 会话并落盘。refreshToken 一次性轮换，
// 刷新拿到新值后必须立刻调用（持久化到 code-accounts.json，0600 权限）。
func (p *Pool) SetWebSession(id string, ws WebSession) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, a := range p.accounts {
		if a.ID == id {
			a.web = ws
			_ = p.saveLocked()
			return true
		}
	}
	return false
}

// SetWebSessionError 记录最近一次自动刷新失败；disabled=true 表示 refreshToken 已被
// 上游拒绝（401/403），不再参与自动刷新（重新粘贴 Web 会话后清除）。
func (p *Pool) SetWebSessionError(id, msg string, disabled bool) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, a := range p.accounts {
		if a.ID == id {
			a.web.Error = msg
			a.web.ErrorAt = time.Now().Format(time.RFC3339)
			if disabled {
				a.web.Disabled = true
			}
			_ = p.saveLocked()
			return true
		}
	}
	return false
}

// WebRefreshTarget 待自动刷新额度快照的账号（调度窗口内，有可用 refreshToken）。
type WebRefreshTarget struct {
	ID    string
	Label string
}

// WebRefreshTargets 返回本轮该自动刷新额度快照的账号：调度窗口内（= 会接流量的号）、
// 存了 Web 会话 refreshToken 且未被标记失效，并且距上次成功刷新 ≥ minAge
// （UpdatedAt 为空视作需要刷新）。窗口外的号不接流量、余额不变，等入窗后的下一轮自动补上。
func (p *Pool) WebRefreshTargets(minAge time.Duration, now time.Time) []WebRefreshTarget {
	p.mu.Lock()
	defer p.mu.Unlock()
	win := p.schedWindowLocked(now, nil)
	var out []WebRefreshTarget
	for _, w := range win {
		a := w.Account
		if a.web.RefreshToken == "" || a.web.Disabled {
			continue
		}
		if minAge > 0 && a.web.UpdatedAt != "" {
			if t, err := time.Parse(time.RFC3339, a.web.UpdatedAt); err == nil && now.Sub(t) < minAge {
				continue
			}
		}
		out = append(out, WebRefreshTarget{ID: a.ID, Label: a.Label})
	}
	return out
}

// List 仅读本地状态与最近一次用量快照，绝不触发 /me 或续期。
func (p *Pool) List() []View {
	views, _ := p.ListAndStats()
	return views
}

// ListAndStats 让列表位次和统计共用同一个调度窗口，避免在响应中途换号。
func (p *Pool) ListAndStats() ([]View, map[string]any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	win := p.schedWindowLocked(now, nil)
	out := make([]View, len(p.accounts))
	for i, a := range p.accounts {
		out[i] = p.viewOf(a, now)
	}
	for i, a := range win {
		out[a.index].InWindow = true
		out[a.index].WindowRank = i + 1
	}
	return out, p.statsLocked(now, win)
}

func anyInt(v any) int {
	switch t := v.(type) {
	case float64:
		return int(t)
	case int:
		return t
	case int64:
		return int(t)
	}
	return 0
}

// Stats 给 /healthz 的窗口只放账号 ID，避免暴露用户填写的标签。
func (p *Pool) Stats() map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	return p.statsLocked(now, p.schedWindowLocked(now, nil))
}

func (p *Pool) statsLocked(now time.Time, win []rankedAccount) map[string]any {
	var enabled, loggedIn, cooling, available, known, estimated int
	var req int64
	var prepaid float64
	for _, a := range p.accounts {
		if a.Enabled {
			enabled++
		}
		logged := a.svc != nil && a.svc.LoggedIn()
		if logged {
			loggedIn++
		}
		if now.Before(a.CooldownUntil) {
			cooling++
		} else if a.Enabled && logged {
			available++
			// 与调度排序同口径（prepaidSnapshot）：精确 Prepaid 优先，旧快照按赠送余额近似
			// 计入并单独用 available_prepaid_estimated 标明个数；未知（无快照）不计入。
			if v, ok, est := a.prepaidSnapshot(); ok {
				prepaid += v
				known++
				if est {
					estimated++
				}
			}
		}
		req += a.Requests
	}
	window := make([]string, len(win))
	for i, a := range win {
		window[i] = a.ID
	}
	return map[string]any{
		"total": len(p.accounts), "enabled": enabled, "logged_in": loggedIn, "cooling": cooling, "requests": req,
		"available": available, "window": window, "available_prepaid": prepaid, "available_prepaid_known": known,
		"available_prepaid_estimated": estimated,
	}
}

// LoggedIn 是否有任一生效账号已登录（引擎入口检查用）。
func (p *Pool) LoggedIn() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, a := range p.accounts {
		if a.Enabled && a.svc != nil && a.svc.LoggedIn() {
			return true
		}
	}
	return false
}

// AccountRef 选中账号的标识（请求日志 / 面板展示用，脱敏：只有 ID 与展示名）。
type AccountRef struct {
	ID    string `json:"account_id"`
	Label string `json:"account_label,omitempty"`
}

// PickSlot 记录同一条调用链上最近一次选中的 Code 池账号。
//
// 由 WithPickSlot 挂到 context 上，Pool.SATExpiring 每次选号时写入；引擎会话
// 持有自己的槽（code.Session.Pick）：新建会话时按游标轮询选中一个账号并 pin 住，
// 之后同一会话的 fetch_service_account_token 续签都用同一账号，直到该账号不可用
// （冷却 / 禁用 / 未登录）再换下一个并更新槽。
type PickSlot struct {
	mu  sync.Mutex
	ref AccountRef
}

// Get 返回最近一次选中的账号（零值 = 尚未选号）。
func (s *PickSlot) Get() AccountRef {
	if s == nil {
		return AccountRef{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ref
}

func (s *PickSlot) set(ref AccountRef) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.ref = ref
	s.mu.Unlock()
}

type pickSlotKey struct{}

// WithPickSlot 返回带新选号槽的 ctx 与槽指针（调用方读取选号结果）。
func WithPickSlot(ctx context.Context) (context.Context, *PickSlot) {
	slot := &PickSlot{}
	return context.WithValue(ctx, pickSlotKey{}, slot), slot
}

// EnsurePickSlot 复用 ctx 里已有的选号槽，没有则新建一个挂上。
func EnsurePickSlot(ctx context.Context) (context.Context, *PickSlot) {
	if slot, ok := ctx.Value(pickSlotKey{}).(*PickSlot); ok && slot != nil {
		return ctx, slot
	}
	return WithPickSlot(ctx)
}

func pickSlotFrom(ctx context.Context) *PickSlot {
	if ctx == nil {
		return nil
	}
	slot, _ := ctx.Value(pickSlotKey{}).(*PickSlot)
	return slot
}

// usableLocked 账号当前是否可参与选号（启用、已登录、未冷却）。调用方需持有 p.mu。
func (a *Account) usableLocked(now time.Time) bool {
	return a.Enabled && !now.Before(a.CooldownUntil) && a.svc != nil && a.svc.LoggedIn()
}

func isQuotaExhausted(err error) bool {
	var apiErr *sat.APIError
	if errors.As(err, &apiErr) {
		return apiErr.Status == 402 && strings.EqualFold(apiErr.Code, "quota_exhausted")
	}
	// 兼容只返回文本的 Provider，不能因请求 ID 等碰巧含 402 就清零。
	return strings.Contains(strings.ToLower(err.Error()), "quota_exhausted")
}

func (p *Pool) markResult(a *Account, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err == nil {
		a.Requests++
		a.LastUsedAt = time.Now()
		// 成功即清零连败：账号恢复「干净」，调度排序回到最前。
		// 落盘：状态有变更（清错误/冷却/连败）时立即写；纯成功也把 requests 计数与
		// last_ok_at 按 countSaveInterval 节流写（重启后最多丢最后 ~30 秒成功计数）。
		cleared := a.LastError != "" || !a.CooldownUntil.IsZero() || a.FailStreak != 0
		a.LastError = ""
		a.CooldownUntil = time.Time{}
		a.FailStreak = 0
		now := time.Now()
		if cleared || a.savedAt.IsZero() || now.Sub(a.savedAt) >= countSaveInterval {
			a.savedAt = now
			_ = p.saveLocked()
		}
		p.record("info", "ok", a, fmt.Sprintf("最近取 SAT 成功（该账号累计 %d 次）", a.Requests))
		return
	}
	a.Errors++
	a.LastError = err.Error()
	zeroed := false
	if isQuotaExhausted(err) {
		a.quotaMu.Lock()
		if a.quota.Prepaid != nil && *a.quota.Prepaid != 0 {
			// 替换指针，已返回的快照不随并发 402 变动。旧快照仍为未知。
			a.quota.Prepaid = new(float64)
			zeroed = true
		}
		a.quotaMu.Unlock()
	}
	now := time.Now()
	if now.Before(a.CooldownUntil) {
		// 同一轮并发失败只计错误次数，不重复退避；若后到的 402 修正了快照需立即落盘，
		// 否则错误计数也按 countSaveInterval 节流落盘（不抬高退避指数）。
		if zeroed || a.savedAt.IsZero() || now.Sub(a.savedAt) >= countSaveInterval {
			a.savedAt = now
			_ = p.saveLocked()
		}
		return
	}
	a.FailStreak++
	d, reason := p.satBackoff(err, a.FailStreak)
	a.CooldownUntil = now.Add(d)
	a.savedAt = now
	_ = p.saveLocked()
	p.record("error", "fail", a, fmt.Sprintf("取 SAT 失败（%s · 连败 %d → 冷却 %s），冷却至 %s：%v",
		reason, a.FailStreak, d.Round(time.Second), a.CooldownUntil.Format("15:04:05"), err))
	p.logf("[codepool] 账号 %s(%s) 失败（连败 %d，冷却 %s），冷却至 %s: %v",
		a.Label, a.ID, a.FailStreak, d.Round(time.Second), a.CooldownUntil.Format("15:04:05"), err)
}

// SAT 从池里取 SAT；失败自动换下一个账号。
func (p *Pool) SAT(ctx context.Context) (string, error) {
	tok, _, err := p.SATExpiring(ctx)
	return tok, err
}

// SATExpiring 从池里取 SAT 与到期时间（unix 毫秒）。逐个尝试，失败账号冷却并继续。
//
// 选号顺序（2026-12-24 调度策略，mode + batch 见 SetSchedule）：
//   - 先算「调度窗口」：排序最靠前的 batch 个可用账号（启用 / 已登录 / 未冷却），
//     窗口外的账号休眠，不接新流量；
//   - ctx 带选号槽且槽里已 pin 的账号仍在窗口内 → 沿用（同一引擎会话续签不换号）；
//   - 否则在窗口内按模式选号：
//     fill（默认）→ 窗口第 1 个，紧着一个号刷，它 402 冷却后自动换下一个；
//     rr → 从游标起在窗口内轮询（旧行为）；
//   - 失败（401/402/quota_exhausted 等）冷却该账号并继续找下一个，选中结果写入槽。
func (p *Pool) SATExpiring(ctx context.Context) (string, int64, error) {
	slot := pickSlotFrom(ctx)
	var previous AccountRef
	var lastErr error
	tried := map[string]bool{}
	for {
		p.mu.Lock()
		now := time.Now()
		win := p.schedWindowLocked(now, tried)
		var cand *Account
		if previous.ID == "" {
			previous = slot.Get()
		}
		// 先沿用窗口内的会话绑定，再为新会话选号。
		if previous.ID != "" {
			for _, a := range win {
				if a.ID == previous.ID {
					cand = a.Account
					break
				}
			}
		}
		if cand == nil && len(win) > 0 {
			cand = win[0].Account
			if p.schedMode == ScheduleRoundRobin {
				// 保持原有池序游标，窗口排名不等于下一次轮询顺序。
				n := len(p.accounts)
				start, best := p.cursor%n, n
				for _, a := range win {
					if distance := (a.index - start + n) % n; distance < best {
						cand, best = a.Account, distance
					}
				}
				p.cursor = (start + best + 1) % n
			}
		}
		if cand == nil {
			p.mu.Unlock()
			break
		}
		if previous.ID != "" && previous.ID != cand.ID {
			p.record("info", "switch", cand, fmt.Sprintf("从 %s（%s）换到该账号", previous.Label, previous.ID))
		}
		msg := "最近选中该账号取 SAT"
		if cand.FailStreak > 0 {
			msg = fmt.Sprintf("选中该账号取 SAT（连败 %d，探活）", cand.FailStreak)
		}
		p.record("info", "pick", cand, msg)
		previous = AccountRef{ID: cand.ID, Label: cand.Label}
		slot.set(previous)
		p.mu.Unlock()
		tried[cand.ID] = true
		tok, exp, err := cand.svc.SATExpiring(ctx)
		if err != nil && ctx.Err() != nil {
			// 请求上下文已结束（超时 / 取消）：不是账号故障，不计错误也不冷却，
			// 否则一次超时会把还没试到的账号批量打成默认冷却。
			return "", 0, err
		}
		p.markResult(cand, err)
		if err == nil {
			return tok, exp, nil
		}
		lastErr = err
	}
	if lastErr != nil {
		p.mu.Lock()
		p.record("error", "exhausted", nil, fmt.Sprintf("Code 池无可用账号，最后一次错误：%v", lastErr))
		p.mu.Unlock()
		return "", 0, fmt.Errorf("Code 池无可用账号（最后一次错误: %w）", lastErr)
	}
	p.mu.Lock()
	p.record("warn", "exhausted", nil, "Code 池无可用账号（未登录 / 已禁用 / 全部冷却）")
	p.mu.Unlock()
	return "", 0, errors.New("Code 池无可用账号（未登录 / 已禁用 / 全部冷却）")
}

// keepAliveRefresher 可选接口：能主动用 refresh_token 续期 access_token 的 Provider（*sat.Service 实现）。
type keepAliveRefresher interface {
	Refresh(ctx context.Context) error
}

// KeepAliveOnce 对所有启用且已登录的账号做一次保活检查：
// access_token 已过期或将在 lead 内过期 → 调 Refresh 续期（refresh_token 轮换并落盘）；
// 未临近过期的不动（不打扰、不轮换）。结果写进事件流。
func (p *Pool) KeepAliveOnce(ctx context.Context, lead time.Duration) (refreshed, skipped, failed int) {
	p.mu.Lock()
	accts := append([]*Account(nil), p.accounts...)
	logf := p.logf
	p.mu.Unlock()
	now := time.Now()
	for _, a := range accts {
		if ctx.Err() != nil {
			break
		}
		p.mu.Lock()
		enabled, label := a.Enabled, a.Label
		p.mu.Unlock()
		if !enabled || a.svc == nil || !a.svc.LoggedIn() {
			continue
		}
		ref, ok := a.svc.(keepAliveRefresher)
		if !ok {
			continue
		}
		st := a.svc.Status()
		expStr, _ := st["access_token_expires_at"].(string)
		expired, _ := st["access_token_expired"].(bool)
		need := expired || expStr == ""
		if !need {
			if t, err := time.Parse(time.RFC3339, expStr); err == nil {
				need = t.Sub(now) <= lead
			} else {
				need = true
			}
		}
		if !need {
			skipped++
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		err := ref.Refresh(cctx)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			failed++
			// 全池故障时也为调度事件留出空间，完整失败明细仍进日志。
			if failed <= 10 {
				p.mu.Lock()
				p.record("error", "keepalive", a, "保活续期失败："+err.Error())
				p.mu.Unlock()
			}
			logf("[codepool] 保活续期失败 %s(%s): %v", label, a.ID, err)
			continue
		}
		refreshed++
	}
	if refreshed+failed > 0 {
		msg := fmt.Sprintf("保活续期成功 %d，跳过 %d，失败 %d", refreshed, skipped, failed)
		if failed > 10 {
			msg += "（仅列前 10 条失败，完整明细见日志）"
		}
		p.mu.Lock()
		p.record("info", "keepalive", nil, msg)
		p.mu.Unlock()
		logf("[codepool] %s", msg)
	}
	return
}

// StartKeepAlive 后台保活循环：每 interval 检查一次（ctx 取消即退出）。
// 仅在 access_token 过期或距过期 ≤ lead 时才真正续期。
func (p *Pool) StartKeepAlive(ctx context.Context, interval, lead time.Duration) {
	if interval <= 0 {
		return
	}
	go func() {
		// 启动时先检查一次：重启前已经过期的 access_token 不必等第一个 tick
		p.KeepAliveOnce(ctx, lead)
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				p.KeepAliveOnce(ctx, lead)
			}
		}
	}()
}
