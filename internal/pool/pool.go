package pool

import (
	"errors"
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"sync"
	"time"
)

// Config 号池参数。
type Config struct {
	Strategy           string
	IdleWeightPerHour  float64
	IdleWeightMax      float64
	BreakerThreshold   int
	BreakerCooldown    time.Duration
	BreakerCooldownMax time.Duration
	SoftRate           time.Duration
	SoftRateMax        time.Duration
	ModelBlockTTL      time.Duration
	DefaultMaxInFlight int
	// BalanceCooldown 按量密钥（非订阅）402 后的冷却时长。
	// 余额是「充值即恢复」的外部状态，不能像套餐额度那样按天封死。
	BalanceCooldown time.Duration
	// StateKey 是状态文件里 api_key 的加密密钥；空 = 沿用明文落盘（兼容旧部署）。
	StateKey []byte
}

// DefaultConfig 给出一组保守默认值。
func DefaultConfig() Config {
	return Config{
		Strategy:           WeightedRandom,
		IdleWeightPerHour:  0.5,
		IdleWeightMax:      5,
		BreakerThreshold:   3,
		BreakerCooldown:    30 * time.Minute,
		BreakerCooldownMax: 6 * time.Hour,
		SoftRate:           60 * time.Second,
		SoftRateMax:        2 * time.Hour,
		ModelBlockTTL:      24 * time.Hour,
		DefaultMaxInFlight: 8,
		BalanceCooldown:    30 * time.Minute,
	}
}

type cursor struct {
	Strategy  string
	AccountID string
}

// Pool 线程安全的账号池。
type Pool struct {
	mu        sync.Mutex
	byID      map[string]*Account
	order     []string
	pickSeq   uint64
	cursors   map[string]cursor
	cfg       Config
	statePath string
	dirty     bool
}

// New 构造账号池；statePath 为空表示不落盘。
func New(cfg Config, statePath string) *Pool {
	if cfg.Strategy == "" {
		cfg.Strategy = WeightedRandom
	}
	return &Pool{
		byID:      map[string]*Account{},
		cursors:   map[string]cursor{},
		cfg:       cfg,
		statePath: statePath,
	}
}

// Config 返回当前配置副本。
func (p *Pool) Config() Config {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cfg
}

// Strategy 返回当前策略。
func (p *Pool) Strategy() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cfg.Strategy
}

// SetStrategy 热切换策略并清空游标。
func (p *Pool) SetStrategy(s string) error {
	s = strings.ToLower(strings.TrimSpace(s))
	switch s {
	case WeightedRandom, RoundRobin, SequentialExhaust:
	default:
		return fmt.Errorf("未知策略 %q（可选 %s / %s / %s）", s, WeightedRandom, RoundRobin, SequentialExhaust)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cfg.Strategy = s
	p.cursors = map[string]cursor{}
	p.dirty = true
	return nil
}

// Add 加入或更新账号；已存在时不覆盖运行时状态。
func (p *Pool) Add(apiKey, label string, enabled *bool, weightScale *float64, maxInFlight *int) (*Account, error) {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return nil, errors.New("api_key 不能为空")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	id := IDFor(apiKey)
	if a, ok := p.byID[id]; ok {
		a.APIKey = apiKey
		if label != "" {
			a.Label = label
		}
		if enabled != nil {
			a.Enabled = *enabled
		}
		if weightScale != nil && *weightScale > 0 {
			a.WeightScale = *weightScale
		}
		if maxInFlight != nil {
			a.MaxInFlight = *maxInFlight
		}
		p.dirty = true
		return a, nil
	}
	mif := p.cfg.DefaultMaxInFlight
	if maxInFlight != nil {
		mif = *maxInFlight
	}
	a := NewAccount(apiKey, label, mif)
	if enabled != nil {
		a.Enabled = *enabled
	}
	if weightScale != nil && *weightScale > 0 {
		a.WeightScale = *weightScale
	}
	p.byID[id] = a
	p.order = append(p.order, id)
	p.dirty = true
	return a, nil
}

// Remove 删除账号。
func (p *Pool) Remove(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.byID[id]; !ok {
		return false
	}
	delete(p.byID, id)
	next := p.order[:0]
	for _, x := range p.order {
		if x != id {
			next = append(next, x)
		}
	}
	p.order = next
	p.dirty = true
	return true
}

// Get 按 id 取账号。
func (p *Pool) Get(id string) *Account {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.byID[id]
}

// All 返回全部账号（快照切片）。
func (p *Pool) All() []*Account {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]*Account, 0, len(p.order))
	for _, id := range p.order {
		out = append(out, p.byID[id])
	}
	return out
}

// Update 修改可调字段。
func (p *Pool) Update(id string, label *string, enabled *bool, weightScale *float64, maxInFlight *int) (*Account, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	a, ok := p.byID[id]
	if !ok {
		return nil, false
	}
	if label != nil {
		a.Label = *label
	}
	if enabled != nil {
		a.Enabled = *enabled
	}
	if weightScale != nil && *weightScale > 0 {
		a.WeightScale = *weightScale
	}
	if maxInFlight != nil {
		a.MaxInFlight = *maxInFlight
	}
	p.dirty = true
	return a, true
}

// SetMeta 更新账号的上游基址与密钥类型；空串表示不改动。
// baseURL 必须是归一化后的基址（由 upstream.Normalize 处理），这里只做去尾斜杠。
func (p *Pool) SetMeta(id, baseURL, kind string) (*Account, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	a, ok := p.byID[id]
	if !ok {
		return nil, false
	}
	if b := strings.TrimSpace(baseURL); b != "" {
		a.BaseURL = strings.TrimRight(b, "/")
	}
	switch kind {
	case KindCP, KindProject, KindPayg:
		a.Kind = kind
	}
	p.dirty = true
	return a, true
}

// Reset 清空冷却 / 熔断 / 降级 / 模型台账，保留统计。
func (p *Pool) Reset(id string) (*Account, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	a, ok := p.byID[id]
	if !ok {
		return nil, false
	}
	a.CooldownUntil = time.Time{}
	a.CooldownKind = ""
	a.CooldownReason = ""
	a.BreakerUntil = time.Time{}
	a.BreakerFails = 0
	a.DegradeUntil = time.Time{}
	a.DegradeFails = 0
	a.ModelBlocked = map[string]time.Time{}
	p.dirty = true
	return a, true
}

// Pick 按过滤链 + 策略选一个账号；无可用返回 nil。
//
// 过滤：tried / 账号健康 / 模型授权 / 在途未满。全部落空时走兜底，
// 兜底同样遵守模型授权 —— 否则「所有账号对该模型都无权限」会退化成
// 每个请求都白打一次上游 403。
func (p *Pool) Pick(model string, tried map[string]bool) *Account {
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()

	cands := make([]*Account, 0, len(p.order))
	for _, id := range p.order {
		a := p.byID[id]
		if a == nil || tried[id] || !a.HealthyForModel(now, model) || a.InFlightFull() {
			continue
		}
		cands = append(cands, a)
	}
	if len(cands) == 0 {
		return p.pickEarliestExpiry(now, tried, model)
	}
	if p.cfg.Strategy != WeightedRandom {
		return p.pickOrdered(cands, model)
	}

	type scored struct {
		a *Account
		w float64
	}
	list := make([]scored, 0, len(cands))
	for _, a := range cands {
		list = append(list, scored{a, p.weightOf(a, now)})
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].w != list[j].w {
			return list[i].w > list[j].w
		}
		return list[i].a.ID < list[j].a.ID
	})
	if len(list) > topN {
		list = list[:topN]
	}

	eligible := make([]*Account, 0, len(list))
	for _, x := range list {
		if now.Sub(x.a.LastUsed) >= minPickGap {
			eligible = append(eligible, x.a)
		}
	}
	if len(eligible) == 0 {
		// 短名单全部刚被用过：在全候选中取最久未用（usedSeq 严格全序，
		// 不依赖时钟精度）。
		best := cands[0]
		for _, a := range cands[1:] {
			if a.UsedSeq < best.UsedSeq {
				best = a
			}
		}
		return best
	}
	return p.weightedChoice(eligible, now)
}

// weightOf 权重 = (1 + 闲置补偿) × 手动倍率。
func (p *Pool) weightOf(a *Account, now time.Time) float64 {
	w := 1.0
	if a.LastUsed.IsZero() {
		w += p.cfg.IdleWeightMax
	} else {
		idle := now.Sub(a.LastUsed).Hours() * p.cfg.IdleWeightPerHour
		if idle < 0 {
			idle = 0
		}
		if idle > p.cfg.IdleWeightMax {
			idle = p.cfg.IdleWeightMax
		}
		w += idle
	}
	scale := a.WeightScale
	if scale <= 0 {
		scale = 1
	}
	return w * scale
}

func (p *Pool) weightedChoice(cands []*Account, now time.Time) *Account {
	total := 0.0
	for _, a := range cands {
		total += p.weightOf(a, now)
	}
	if total <= 0 {
		return cands[rand.Intn(len(cands))]
	}
	r := rand.Float64() * total
	acc := 0.0
	for _, a := range cands {
		acc += p.weightOf(a, now)
		if acc >= r {
			return a
		}
	}
	return cands[len(cands)-1]
}

// pickOrdered round_robin / sequential_exhaust。
func (p *Pool) pickOrdered(cands []*Account, model string) *Account {
	sorted := make([]*Account, len(cands))
	copy(sorted, cands)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].ID < sorted[j].ID })

	key := model + "\x1f" + p.cfg.Strategy
	cur, has := p.cursors[key]
	if !has || cur.Strategy != p.cfg.Strategy {
		cur = cursor{Strategy: p.cfg.Strategy}
	}

	var selected *Account
	if p.cfg.Strategy == SequentialExhaust && cur.AccountID != "" {
		for _, a := range sorted {
			if a.ID == cur.AccountID {
				selected = a
				break
			}
		}
	}
	if selected == nil {
		if cur.AccountID == "" {
			selected = sorted[0]
		} else {
			selected = sorted[0]
			for _, a := range sorted {
				if a.ID > cur.AccountID {
					selected = a
					break
				}
			}
		}
	}
	p.cursors[key] = cursor{Strategy: p.cfg.Strategy, AccountID: selected.ID}
	p.dirty = true
	return selected
}

// pickEarliestExpiry 全冷却兜底：挑最早恢复的一个；禁用与模型无权限的不参与。
func (p *Pool) pickEarliestExpiry(now time.Time, tried map[string]bool, model string) *Account {
	if p.cfg.Strategy != WeightedRandom {
		return nil // 有序策略等待恢复，不提前试探
	}
	var best *Account
	var bestAt time.Time
	for _, id := range p.order {
		a := p.byID[id]
		if a == nil || tried[id] || !a.Enabled {
			continue
		}
		if model != "" {
			if until, ok := a.ModelBlocked[model]; ok && now.Before(until) {
				continue
			}
		}
		at := a.CooldownUntil
		if a.BreakerUntil.After(at) {
			at = a.BreakerUntil
		}
		if a.DegradeUntil.After(at) {
			at = a.DegradeUntil
		}
		if best == nil || at.Before(bestAt) {
			best, bestAt = a, at
		}
	}
	return best
}

// Acquire 尝试占用一个在途名额。
func (p *Pool) Acquire(a *Account) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if a.MaxInFlight > 0 && a.InFlight >= a.MaxInFlight {
		return false
	}
	a.InFlight++
	p.pickSeq++
	a.LastUsed = time.Now()
	a.UsedSeq = p.pickSeq
	a.Requests++
	return true
}

// Release 释放在途名额。
func (p *Pool) Release(a *Account) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if a.InFlight > 0 {
		a.InFlight--
	}
}

// Usage 一次调用的用量。
type Usage struct {
	PromptTokens     int64
	CompletionTokens int64
	TotalTokens      int64
	// CachedTokens 是 prompt cache 命中的输入 token（prompt_tokens 的子集）。
	CachedTokens int64
}

// NoteSuccess 记录成功：清熔断/降级计数、写模型成功台账、累加用量。
func (p *Pool) NoteSuccess(a *Account, model string, u Usage) {
	p.mu.Lock()
	defer p.mu.Unlock()
	a.BreakerFails = 0
	a.DegradeFails = 0
	if model != "" {
		a.ModelOK[model] = time.Now()
		delete(a.ModelBlocked, model)
	}
	a.PromptTokens += u.PromptTokens
	a.CompletionTokens += u.CompletionTokens
	a.TotalTokens += u.TotalTokens
	p.dirty = true
}

// Action 一次错误处置的结果。
type Action struct {
	Kind       string `json:"kind"`
	Status     int    `json:"status"`
	RetryOther bool   `json:"retry_other"`
	Cooldown   string `json:"cooldown,omitempty"`
	Disabled   bool   `json:"disabled,omitempty"`
	Note       string `json:"note,omitempty"`
}

// NoteError 按错误种类施加处置。
func (p *Pool) NoteError(a *Account, model string, status int, body string) Action {
	kind := Classify(status, body)
	now := time.Now()
	act := Action{Kind: kind, Status: status, RetryOther: true}

	p.mu.Lock()
	defer p.mu.Unlock()
	a.Errors++
	a.LastError = fmt.Sprintf("%d %s", status, kind)
	a.LastErrorAt = now
	p.dirty = true

	switch kind {
	case KindModelNotEntitel:
		key := model
		if key == "" {
			key = "*"
		}
		a.ModelBlocked[key] = now.Add(p.cfg.ModelBlockTTL)
		delete(a.ModelOK, key)
		act.RetryOther = true
		act.Note = fmt.Sprintf("模型 %q 未在套餐内，已对该账号打 %s 跳过标记", key, p.cfg.ModelBlockTTL)
		return act

	case KindCredsDead:
		a.Enabled = false
		a.CooldownReason = "凭证失效（401）"
		act.Disabled = true
		act.Note = fmt.Sprintf("账号 %s 凭证失效，已自动禁用", a.Label)
		return act

	case KindHardCredit:
		// 订阅密钥：额度按日重置，锁到次日 04:00 是对的。
		// 按量密钥：余额充值即恢复，锁一天等于自断供给，改为固定短冷却。
		if a.KindOrDefault() == KindCP {
			a.CooldownUntil = nextDayAt(now, dayStartHour)
			a.CooldownKind = CoolHard
			a.CooldownReason = "套餐额度不足"
			act.Cooldown = CoolHard
			act.Note = "订阅额度不足，冷却至次日 04:00"
			return act
		}
		d := p.cfg.BalanceCooldown
		if d <= 0 {
			d = 30 * time.Minute
		}
		a.CooldownUntil = now.Add(d)
		a.CooldownKind = CoolBalance
		a.CooldownReason = "余额不足（按量）"
		act.Cooldown = CoolBalance
		act.Note = fmt.Sprintf("按量余额不足，冷却 %s；充值后可在面板清冷却", d)
		return act

	case KindSoftRate, KindForbidden:
		d := p.softDuration(a)
		if until := now.Add(d); until.After(a.CooldownUntil) {
			a.CooldownUntil = until
		}
		a.CooldownKind = CoolSoft
		if kind == KindSoftRate {
			a.CooldownReason = "429 限流"
		} else {
			a.CooldownReason = "403 拒绝"
		}
		act.Cooldown = CoolSoft
		return act

	case KindNotFound:
		if until := now.Add(30 * time.Second); until.After(a.CooldownUntil) {
			a.CooldownUntil = until
		}
		a.CooldownKind = CoolNotFound
		a.CooldownReason = "上游 404"
		act.Cooldown = CoolNotFound
		return act

	case KindBadRequest:
		act.RetryOther = false
		act.Note = "参数错误，不换号"
		return act

	case KindServer:
		a.BreakerFails++
		if a.BreakerFails >= p.cfg.BreakerThreshold {
			d := p.cfg.BreakerCooldown
			for i := p.cfg.BreakerThreshold; i < a.BreakerFails; i++ {
				d *= 2
				if d >= p.cfg.BreakerCooldownMax {
					d = p.cfg.BreakerCooldownMax
					break
				}
			}
			a.BreakerUntil = now.Add(d)
			act.Note = "触发熔断"
		}
		return act

	default:
		return act
	}
}

// softDuration 软冷却时长：基数 × 2^streak，封顶 SoftRateMax。
func (p *Pool) softDuration(a *Account) time.Duration {
	streak := a.DegradeFails
	if streak > 8 {
		streak = 8
	}
	d := p.cfg.SoftRate
	for i := 0; i < streak; i++ {
		d *= 2
		if d >= p.cfg.SoftRateMax {
			return p.cfg.SoftRateMax
		}
	}
	a.DegradeFails++
	return d
}

// Stats 汇总统计。
type Stats struct {
	Accounts    int      `json:"accounts"`
	Healthy     int      `json:"healthy"`
	Cooling     int      `json:"cooling"`
	Breaker     int      `json:"breaker"`
	Disabled    int      `json:"disabled"`
	InFlight    int      `json:"in_flight"`
	Requests    int64    `json:"requests"`
	Errors      int64    `json:"errors"`
	TotalTokens int64    `json:"total_tokens"`
	Strategy    string   `json:"strategy"`
	ModelsSeen  []string `json:"models_seen"`
}

// Stats 生成统计快照。
func (p *Pool) Stats() Stats {
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	s := Stats{Accounts: len(p.order), Strategy: p.cfg.Strategy}
	seen := map[string]struct{}{}
	for _, id := range p.order {
		a := p.byID[id]
		if a.Healthy(now) {
			s.Healthy++
		}
		if now.Before(a.CooldownUntil) {
			s.Cooling++
		}
		if now.Before(a.BreakerUntil) {
			s.Breaker++
		}
		if !a.Enabled {
			s.Disabled++
		}
		s.InFlight += a.InFlight
		s.Requests += a.Requests
		s.Errors += a.Errors
		s.TotalTokens += a.TotalTokens
		for m := range a.ModelOK {
			seen[m] = struct{}{}
		}
	}
	for m := range seen {
		s.ModelsSeen = append(s.ModelsSeen, m)
	}
	sort.Strings(s.ModelsSeen)
	return s
}

// View 全部账号的脱敏视图。
func (p *Pool) View() []AccountView {
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]AccountView, 0, len(p.order))
	for _, id := range p.order {
		out = append(out, p.byID[id].View(now))
	}
	return out
}

// ModelMatrix 模型 → 可用账号标签。
func (p *Pool) ModelMatrix() map[string][]string {
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	out := map[string][]string{}
	for _, id := range p.order {
		a := p.byID[id]
		if !a.Enabled {
			continue
		}
		for m := range a.ModelOK {
			if until, ok := a.ModelBlocked[m]; ok && now.Before(until) {
				continue
			}
			label := a.Label
			if label == "" {
				label = a.ID
			}
			out[m] = append(out[m], label)
		}
	}
	for m := range out {
		sort.Strings(out[m])
	}
	return out
}

// nextDayAt 返回下一个 hour 点的时刻。
func nextDayAt(now time.Time, hour int) time.Time {
	t := time.Date(now.Year(), now.Month(), now.Day(), hour, 0, 0, 0, now.Location())
	if !t.After(now) {
		t = t.Add(24 * time.Hour)
	}
	return t
}

// 模型实测状态。区分三态是必要的：目录里有 78 个模型，但密钥套餐往往只覆盖
// 其中一两个，客户端若分不清「不可用」和「没试过」，就会拿 403 去反复试错。
const (
	StatusAvailable = "available" // 至少一个启用账号成功调过，且未被屏蔽
	StatusBlocked   = "blocked"   // 见过的账号全部被 403 屏蔽（不在套餐内）
	StatusUnknown   = "unknown"   // 没有任何账号试过
)

// ModelStatus 返回某模型在池里的实测状态。
//
// 与 ModelMatrix 的区别：ModelMatrix 只给「现在能用的」，用于选号；
// ModelStatus 还要能回答「为什么不能用」，用于对外标注。
func (p *Pool) ModelStatus(model string) string {
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	seen := false
	for _, id := range p.order {
		a := p.byID[id]
		if !a.Enabled {
			continue
		}
		if until, ok := a.ModelBlocked[model]; ok && now.Before(until) {
			// 只有未过期的屏蔽才算「确认不可用」；过期的回到可试状态，
			// 否则模型会永久停在 blocked，再也没机会恢复。
			seen = true
			continue
		}
		if _, ok := a.ModelOK[model]; ok {
			return StatusAvailable
		}
	}
	if seen {
		return StatusBlocked
	}
	return StatusUnknown
}
