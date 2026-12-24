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
	// okSavedAt 最近一次把 last_ok_at 落盘的时间（成功路径限流落盘，避免每个请求写索引）
	okSavedAt time.Time
	quota     Quota
	quotaMu   sync.RWMutex
}

// Quota 账号额度快照（来自 Web 会话：REWARD credits / 余额）+ 实时用量（code token 的 /me）。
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
	mu       sync.Mutex
	dir      string
	tpl      sat.Config
	accounts []*Account
	cursor   int
	logf     func(string, ...any)
	events   []Event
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
	// 排序见 rankLess（连败次数升序 → 池内顺序）。
	// fill 模式下窗口内只打第 1 个；rr 模式下窗口内轮询。
	schedMode  string
	schedBatch int
}

// defaultCooldownExhausted 是 402 quota_exhausted 的默认冷却时长（可用
// SetCooldownExhausted / SOPHTEAM_CODEPOOL_COOLDOWN_EXHAUSTED 覆盖）。
const defaultCooldownExhausted = 6 * time.Hour

// defaultCooldownMax 是指数退避的冷却上限（SOPHTEAM_CODEPOOL_COOLDOWN_MAX）。
const defaultCooldownMax = 24 * time.Hour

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
	Kind         string    `json:"kind"`  // pick / ok / fail / exhausted / reset / toggle / add / remove / load
	Message      string    `json:"message"`
}

const maxEvents = 200

func (p *Pool) record(level, kind string, a *Account, msg string) {
	ev := Event{At: time.Now(), Level: level, Kind: kind, Message: msg}
	if a != nil {
		ev.AccountID, ev.AccountLabel = a.ID, a.Label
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
	n := len(p.events)
	if limit <= 0 || limit > n {
		limit = n
	}
	out := make([]Event, 0, limit)
	for i := n - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, p.events[i])
	}
	return out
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
	InWindow bool `json:"in_window,omitempty"`
	// 额度快照 + 实时用量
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
	UserID        string   `json:"user_id,omitempty"`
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
	msg := strings.ToLower(err.Error())
	var base, capD time.Duration
	switch {
	case strings.Contains(msg, "quota_exhausted") || strings.Contains(msg, "402"):
		base, capD = p.exhaustedCooldown(), p.cooldownCeiling()
		reason = "402 配额/额度耗尽（预付余额为 0，充值/赠金到账后点「清冷却」）"
	case strings.Contains(msg, "401") || strings.Contains(msg, "unauthorized"):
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

// prepaidSortKey 返回该账号的预付余额（赠送 + 充值，即租约准入看的「能烧的钱」）
// 与是否已知：优先用快照里的 Prepaid；旧快照（v0.3.77 前）没有该字段，用 赠送余额
// 近似（实测充值余额为 0）。没有额度快照的账号视为未知（排序靠后）。
func (a *Account) prepaidSortKey() (float64, bool) {
	a.quotaMu.RLock()
	q := a.quota
	a.quotaMu.RUnlock()
	if q.Prepaid != nil {
		return *q.Prepaid, true
	}
	if q.QuotaAt != "" {
		return q.Gift, true
	}
	return 0, false
}

// schedWindowLocked 返回当前参与调度的账号窗口：可用账号（跳过 tried）按
// rankLess 排序后取前 schedBatch 个。窗口外的账号处于休眠——不接新流量，也不轮询。
//
// 排序（rankLess）：
//  1. 连败次数升序：干净号（连败 0，含刚成功过的）排在连败号（冷却到期后的死号）
//     前面——死号不会插队回窗口最前被集体探测，只有干净号用尽才轮到它探活；
//  2. 预付余额升序（正排）：余额少的先刷，先烧完先退出，把余额多的留到最后；
//     余额未知（无额度快照）的排在已知之后；
//  3. 池内顺序（SliceStable）。
//
// 调用方需持有 p.mu。
func (p *Pool) schedWindowLocked(now time.Time, tried map[string]bool) []*Account {
	batch := p.schedBatch
	if batch < 1 {
		batch = 1
	}
	cands := make([]*Account, 0, len(p.accounts))
	for _, a := range p.accounts {
		if tried[a.ID] || !a.usableLocked(now) {
			continue
		}
		cands = append(cands, a)
	}
	sort.SliceStable(cands, func(i, j int) bool {
		if cands[i].FailStreak != cands[j].FailStreak {
			return cands[i].FailStreak < cands[j].FailStreak
		}
		pi, ki := cands[i].prepaidSortKey()
		pj, kj := cands[j].prepaidSortKey()
		if ki != kj {
			return ki // 已知余额的排在未知之前
		}
		if ki && pi != pj {
			return pi < pj // 正排：预付余额少的优先刷
		}
		return false // 同余额保持池内顺序（SliceStable）
	})
	if len(cands) > batch {
		cands = cands[:batch]
	}
	return cands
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
				if e.CooldownUntil != "" {
					if t, err := time.Parse(time.RFC3339, e.CooldownUntil); err == nil {
						a.CooldownUntil = t
					}
				}
				a.LastError = e.LastError
				a.FailStreak = e.FailStreak
				if e.LastOKAt != "" {
					if t, err := time.Parse(time.RFC3339, e.LastOKAt); err == nil {
						a.LastUsedAt = t
						a.okSavedAt = t
					}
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
		if e.LastOKAt != "" {
			if t, err := time.Parse(time.RFC3339, e.LastOKAt); err == nil {
				acct.LastUsedAt = t
				acct.okSavedAt = t
			}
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
		if qv.QuotaAt != "" || qv.PlanCode != "" || qv.Balance > 0 || qv.UserID != "" {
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
		doc.Accounts = append(doc.Accounts, indexEntry{
			ID: a.ID, Label: a.Label, Enabled: a.Enabled,
			CreatedAt: a.CreatedAt.Format(time.RFC3339), StateFile: a.stateFile, Quota: qp,
			CooldownUntil: cd, LastError: a.LastError,
			FailStreak: a.FailStreak, LastOKAt: okAt,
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
				_ = os.Remove(filepath.Join(p.dir, a.stateFile))
			}
			p.record("info", "remove", a, "账号从 Code 池移除")
			p.accounts = append(p.accounts[:i], p.accounts[i+1:]...)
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
	v.Prepaid, v.CreditLimit, v.Debt = q.Prepaid, q.CreditLimit, q.Debt
	v.UserID = q.UserID
	if v.UserID == "" && a.svc != nil {
		if up, ok := a.svc.(interface{ UserID() string }); ok {
			v.UserID = up.UserID()
		}
	}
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

// List 全部账号视图（含主账号）。顺带用 code 凭证查 /me 的实时用量（失败只记 quota_error）。
func (p *Pool) List() []View {
	p.mu.Lock()
	now := time.Now()
	accts := append([]*Account(nil), p.accounts...)
	out := make([]View, 0, len(accts))
	for _, a := range accts {
		out = append(out, p.viewOf(a, now))
	}
	// 标记当前调度窗口内（参与选号）的账号，面板显示「调度中」。
	win := p.schedWindowLocked(now, nil)
	inWin := make(map[string]bool, len(win))
	for _, a := range win {
		inWin[a.ID] = true
	}
	for i := range out {
		out[i].InWindow = inWin[out[i].ID]
	}
	p.mu.Unlock()

	type usageProv interface {
		Usage(ctx context.Context) (map[string]any, error)
	}
	for i, a := range accts {
		up, ok := a.svc.(usageProv)
		if !ok || a.svc == nil || !a.svc.LoggedIn() {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		u, err := up.Usage(ctx)
		cancel()
		if err != nil {
			out[i].QuotaError = err.Error()
			continue
		}
		out[i].DailyUsed = anyInt(u["dailyUsed"])
		out[i].DailyLimit = anyInt(u["dailyLimit"])
		out[i].MonthlyUsed = anyInt(u["monthlyUsed"])
		out[i].MonthlyLimit = anyInt(u["monthlyLimit"])
	}
	return out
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

// Stats 概览。
func (p *Pool) Stats() map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	var enabled, loggedIn, cooling int
	var req int64
	for _, a := range p.accounts {
		if a.Enabled {
			enabled++
		}
		if a.svc != nil && a.svc.LoggedIn() {
			loggedIn++
		}
		if now.Before(a.CooldownUntil) {
			cooling++
		}
		req += a.Requests
	}
	return map[string]any{"total": len(p.accounts), "enabled": enabled, "logged_in": loggedIn, "cooling": cooling, "requests": req}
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
	return a.Enabled && a.svc != nil && a.svc.LoggedIn() && !now.Before(a.CooldownUntil)
}

func (p *Pool) markResult(a *Account, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err == nil {
		a.Requests++
		a.LastUsedAt = time.Now()
		// 成功即清零连败：账号恢复「干净」，调度排序回到最前。
		// 只有之前带错误 / 冷却 / 连败时才需要落盘；纯成功不必每次写索引。
		cleared := a.LastError != "" || !a.CooldownUntil.IsZero() || a.FailStreak != 0
		a.LastError = ""
		a.CooldownUntil = time.Time{}
		a.FailStreak = 0
		now := time.Now()
		if cleared || a.okSavedAt.IsZero() || now.Sub(a.okSavedAt) >= 30*time.Second {
			a.okSavedAt = now
			_ = p.saveLocked()
		}
		p.record("info", "ok", a, fmt.Sprintf("取 SAT 成功（累计 %d 次）", a.Requests))
		return
	}
	a.Errors++
	a.LastError = err.Error()
	now := time.Now()
	if now.Before(a.CooldownUntil) {
		// 并发请求同时撞上同一个坏号：已被前一个请求冷却。不重复累加连败
		// （否则一次并发失败会把退避指数抬高），沿用既有冷却即可。
		p.record("warn", "fail", a, fmt.Sprintf("取 SAT 失败（账号已在冷却中，不重复退避）：%v", err))
		return
	}
	a.FailStreak++
	d, reason := p.satBackoff(err, a.FailStreak)
	a.CooldownUntil = now.Add(d)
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
//   - 先算「调度窗口」：池内顺序最靠前的 batch 个可用账号（启用 / 已登录 / 未冷却），
//     窗口外的账号休眠，不接新流量；
//   - ctx 带选号槽且槽里已 pin 的账号仍在窗口内 → 沿用（同一引擎会话续签不换号）；
//   - 否则在窗口内按模式选号：
//     fill（默认）→ 窗口第 1 个，紧着一个号刷，它 402 冷却后自动换下一个；
//     rr → 从游标起在窗口内轮询（旧行为）；
//   - 失败（401/402/quota_exhausted 等）冷却该账号并继续找下一个，选中结果写入槽。
func (p *Pool) SATExpiring(ctx context.Context) (string, int64, error) {
	slot := pickSlotFrom(ctx)
	var lastErr error
	tried := map[string]bool{}
	for {
		p.mu.Lock()
		now := time.Now()
		win := p.schedWindowLocked(now, tried)
		var cand *Account
		// 1) 会话 pin 住的账号仍在调度窗口内 → 沿用（不换号，prompt cache 前缀不变）。
		if slot != nil && len(win) > 0 {
			if pin := slot.Get().ID; pin != "" {
				for _, a := range win {
					if a.ID == pin {
						cand = a
						break
					}
				}
			}
		}
		// 2) 否则在窗口内选号：fill = 窗口第一个；rr = 从游标起在窗口内轮询。
		if cand == nil && len(win) > 0 {
			if p.schedMode == ScheduleRoundRobin {
				n := len(p.accounts)
				for i := 0; i < n && cand == nil; i++ {
					idx := (p.cursor + i) % n
					a := p.accounts[idx]
					for _, w := range win {
						if w == a {
							cand = a
							p.cursor = (idx + 1) % n
							break
						}
					}
				}
			} else {
				cand = win[0]
			}
		}
		if cand != nil {
			msg := "选中该账号取 SAT"
			if cand.FailStreak > 0 {
				msg = fmt.Sprintf("选中该账号取 SAT（连败 %d，探活）", cand.FailStreak)
			}
			p.record("info", "pick", cand, msg)
		}
		p.mu.Unlock()
		if cand == nil {
			break
		}
		tried[cand.ID] = true
		slot.set(AccountRef{ID: cand.ID, Label: cand.Label})
		tok, exp, err := cand.svc.SATExpiring(ctx)
		if err != nil && ctx.Err() != nil {
			// 请求上下文已结束（超时 / 取消）：不是账号故障，不计错误也不冷却，
			// 否则一次超时会把还没试到的账号批量打成默认冷却。
			lastErr = err
			break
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
	p.mu.Unlock()
	now := time.Now()
	for _, a := range accts {
		if !a.Enabled || a.svc == nil || !a.svc.LoggedIn() {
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
			failed++
			p.mu.Lock()
			p.record("error", "keepalive", a, "保活续期失败："+err.Error())
			p.mu.Unlock()
			p.logf("[codepool] 保活续期失败 %s(%s): %v", a.Label, a.ID, err)
			continue
		}
		refreshed++
		p.mu.Lock()
		p.record("info", "keepalive", a, "保活：access_token 自动续期成功")
		p.mu.Unlock()
		p.logf("[codepool] 保活续期成功 %s(%s)", a.Label, a.ID)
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
