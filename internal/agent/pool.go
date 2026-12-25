package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// 池级错误（API 层据此映射 HTTP 状态）。
var (
	// ErrModelNotFound 请求的模型名不在 SophTeam Agent 模型目录里。
	ErrModelNotFound = errors.New("agent: model not found")
	// ErrNoCapacity 池里没有可用的账号 / Agent（未配置账号、账号全部禁用或冷却）。
	ErrNoCapacity = errors.New("agent: no available agent worker")
	// ErrRunFailed Agent 运行失败 / 取消 / 没有产出回复。
	ErrRunFailed = errors.New("agent: run failed")
	// ErrNoAgents 账号在 Sophteam 里没有任何可用 Agent。
	ErrNoAgents = errors.New("agent: account has no agents")
)

// catalogTTL 是模型目录缓存时长；过期后下一次请求会向上游刷新（失败继续用旧目录）。
const catalogTTL = 10 * time.Minute

// ServerID 是团队域默认 server（/api/digital-employee/servers 的 server_id）。
// 该值对所有账号一致（同一 Sophteam 团队域）；可通过配置覆盖。
const defaultServerID = DefaultServerID

// builtinModels 是 /api/digital-employee/models?scope=cloud 的内置兜底目录
// （2026-12-25 实测 13 个；上游拉取失败 / 测试环境无账号时用它保证 /agent/v1/models 可用）。
var builtinModels = []Model{
	{ID: "model-cmodel", DisplayName: "巅峰", Label: "巅峰", Kind: "named", Available: true, PriceFactor: 8},
	{ID: "tier-peak", DisplayName: "卓越", Label: "卓越", Kind: "named", Available: true, PriceFactor: 4},
	{ID: "tier-professional", DisplayName: "专业", Label: "专业", Kind: "named", Available: true, PriceFactor: 2.2},
	{ID: "tier-efficient", DisplayName: "高效", Label: "高效", Kind: "named", Available: true, PriceFactor: 0.6},
	{ID: "model-glm-5-3", DisplayName: "GLM-5.3", Label: "GLM-5.3", Kind: "named", Available: true, PriceFactor: 1.6},
	{ID: "model-qwen-3-8-max", DisplayName: "Qwen3.8-Max", Label: "Qwen3.8-Max", Kind: "named", Available: true, PriceFactor: 1},
	{ID: "model-deepseek-v4-pro", DisplayName: "DeepSeek-V4-Pro", Label: "DeepSeek-V4-Pro", Kind: "named", Available: true, PriceFactor: 1},
	{ID: "model-qmodel-latest-63c08e9a", DisplayName: "Qwen4-Max-Preview", Label: "Qwen4-Max-Preview", Kind: "named", Available: true, PriceFactor: 1},
	{ID: "model-qfmodel", DisplayName: "Qwen3.8-Flash", Label: "Qwen3.8-Flash", Kind: "named", Available: true, PriceFactor: 0.2},
	{ID: "model-kmodel-latest-1bf1c1b6", DisplayName: "Kimi-K3.1-Pro", Label: "Kimi-K3.1-Pro", Kind: "named", Available: true, PriceFactor: 2},
	{ID: "model-gfmodel", DisplayName: "GLM-5.3-Flash", Label: "GLM-5.3-Flash", Kind: "named", Available: true, PriceFactor: 0.2},
	{ID: "model-dfmodel", DisplayName: "DeepSeek-V4.1-Flash-1017", Label: "DeepSeek-V4.1-Flash-1017", Kind: "named", Available: true, PriceFactor: 0.2},
	{ID: "model-mmodel", DisplayName: "MiniMax-M3.1-Flash", Label: "MiniMax-M3.1-Flash", Kind: "named", Available: true, PriceFactor: 0.2},
}

// Agent 是一个可发消息的 SophTeam Agent（池内工作单元；同一时刻只处理一个请求）。
type Agent struct {
	ID       string    `json:"agent_id"`
	ChID     string    `json:"ch_id,omitempty"` // 与 owner 的私聊频道（direct）
	Name     string    `json:"name,omitempty"`
	Model    string    `json:"model,omitempty"` // 当前默认模型 id（缓存；切换后更新）
	Version  int       `json:"version,omitempty"`
	Requests int64     `json:"requests,omitempty"`
	LastUsed time.Time `json:"last_used_at,omitempty"`

	busy      bool
	busySince time.Time
}

// Account 是一个 SophTeam 账号（官网 Web 会话 = accessToken + refreshToken）。
type Account struct {
	ID            string    `json:"id"`
	Label         string    `json:"label"`
	Enabled       bool      `json:"enabled"`
	Token         Token     `json:"token"`
	Agents        []*Agent  `json:"agents,omitempty"`
	Requests      int64     `json:"requests,omitempty"`
	Errors        int64     `json:"errors,omitempty"`
	LastError     string    `json:"last_error,omitempty"`
	CooldownUntil time.Time `json:"cooldown_until,omitempty"` // 冷却截止（暂未自动设置；手动恢复 / 未来限流用）
	LastUsedAt    time.Time `json:"last_used_at,omitempty"`
	CreatedAt     time.Time `json:"created_at,omitempty"`

	client *Client
}

// AccountView 是面板 / 接口用的脱敏视图（不含 token）。
type AccountView struct {
	ID            string      `json:"id"`
	Label         string      `json:"label"`
	Enabled       bool        `json:"enabled"`
	ExpiresAt     string      `json:"expires_at,omitempty"`
	Agents        []AgentView `json:"agents"`
	Requests      int64       `json:"requests"`
	Errors        int64       `json:"errors"`
	LastError     string      `json:"last_error,omitempty"`
	LastUsedAt    string      `json:"last_used_at,omitempty"`
	CooldownUntil string      `json:"cooldown_until,omitempty"`
	CreatedAt     string      `json:"created_at,omitempty"`
}

// AgentView 是池内 Agent 的视图。
type AgentView struct {
	AgentID  string `json:"agent_id"`
	Name     string `json:"name,omitempty"`
	ChID     string `json:"ch_id,omitempty"`
	Model    string `json:"model,omitempty"`
	Busy     bool   `json:"busy"`
	Requests int64  `json:"requests,omitempty"`
	LastUsed string `json:"last_used_at,omitempty"`
}

type stateDoc struct {
	Version  int        `json:"version"`
	Accounts []*Account `json:"accounts"`
}

// Pool 是 SophTeam Agent 账号池：每个账号的每个 Agent 是一个并发工作单元；
// 请求按「模型优先匹配 → 任意空闲」选 Agent，必要时切换 Agent 的默认模型。
type Pool struct {
	mu       sync.Mutex
	path     string
	cfg      Config
	serverID string
	accounts []*Account
	models   []Model
	modelsAt time.Time
	rr       int
	logf     func(string, ...any)

	// 轮询节奏（0 = 默认）：首轮 / 后续运行状态轮询间隔、回复消息重试间隔。
	// 仅测试里调小，生产用默认值。
	pollFirst time.Duration
	pollNext  time.Duration
	pollReply time.Duration
}

// NewPool 构造账号池；statePath 为空 = 不持久化（测试用）。
func NewPool(statePath string, cfg Config) *Pool {
	cfg = cfg.normalized()
	return &Pool{path: statePath, cfg: cfg, serverID: defaultServerID, logf: cfg.Logf}
}

// SetLogf 设置日志输出。
func (p *Pool) SetLogf(f func(string, ...any)) {
	if f != nil {
		p.logf = f
	}
}

// Load 读取持久化的账号状态（文件不存在不算错误）。
func (p *Pool) Load() error {
	if p.path == "" {
		return nil
	}
	buf, err := os.ReadFile(p.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	var doc stateDoc
	if err := json.Unmarshal(buf, &doc); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.accounts = nil
	for _, a := range doc.Accounts {
		if a == nil || a.ID == "" {
			continue
		}
		if a.Agents == nil {
			a.Agents = []*Agent{}
		}
		a.client = NewClient(p.cfg, a.Token, p.tokenCallback(a))
		p.accounts = append(p.accounts, a)
	}
	return nil
}

func (p *Pool) saveLocked() error {
	if p.path == "" {
		return nil
	}
	doc := stateDoc{Version: 1, Accounts: p.accounts}
	buf, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	_ = os.MkdirAll(filepath.Dir(p.path), 0o750)
	return os.WriteFile(p.path, append(buf, '\n'), 0o600)
}

// save 在持锁状态下落盘（调用方不得已持锁）。
func (p *Pool) save() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.saveLocked()
}

// tokenCallback 把客户端刷新后的 token（refreshToken 已轮换）写回账号并落盘。
func (p *Pool) tokenCallback(a *Account) func(Token) {
	return func(t Token) {
		p.mu.Lock()
		a.Token = t
		_ = p.saveLocked()
		p.mu.Unlock()
		p.logf("[agent] 账号 %s 会话已刷新（expires %s）", a.Label, t.Expires.Format("15:04:05"))
	}
}

// AddAccount 用官网 Web 会话（authorized-token cookie 的 accessToken + refreshToken）
// 新增账号：立即发现其名下的 Agent（要求已与 Agent 有私聊频道），失败不落盘。
func (p *Pool) AddAccount(ctx context.Context, label, access, refresh string, expires time.Time) (*AccountView, error) {
	access = strings.TrimSpace(access)
	refresh = strings.TrimSpace(refresh)
	if access == "" {
		return nil, errors.New("agent: 缺 accessToken：先登录官网复制 authorized-token cookie")
	}
	acct := &Account{
		ID:        "sa-" + randHex(6),
		Label:     strings.TrimSpace(label),
		Enabled:   true,
		Token:     Token{Access: access, Refresh: refresh, Expires: expires},
		CreatedAt: time.Now(),
	}
	if acct.Label == "" {
		acct.Label = acct.ID
	}
	acct.client = NewClient(p.cfg, acct.Token, p.tokenCallback(acct))
	agents, err := discoverAgents(ctx, acct.client)
	if err != nil {
		return nil, err
	}
	if len(agents) == 0 {
		return nil, ErrNoAgents
	}
	acct.Agents = agents
	p.mu.Lock()
	p.accounts = append(p.accounts, acct)
	err = p.saveLocked()
	p.mu.Unlock()
	if err != nil {
		return nil, err
	}
	p.logf("[agent] 新增账号 %s（%s）：%d 个 Agent", acct.Label, acct.ID, len(agents))
	v := p.viewOf(acct, time.Now())
	return &v, nil
}

// discoverAgents 发现账号能对话的 Agent：directory 里的 agent 成员 → 详情里的 direct 频道。
func discoverAgents(ctx context.Context, cl *Client) ([]*Agent, error) {
	items, err := cl.Directory(ctx)
	if err != nil {
		return nil, err
	}
	var out []*Agent
	for _, it := range items {
		if it.MemberKind != "agent" || it.MemberID == "" {
			continue
		}
		d, err := cl.AgentDetail(ctx, it.MemberID)
		if err != nil {
			continue
		}
		ch := directChannel(d)
		if ch == "" {
			continue // 没有与本人的私聊频道：不是这个账号的 Agent
		}
		name := strings.TrimSpace(it.DisplayName)
		if name == "" {
			name = strings.TrimSpace(d.Agent.Name)
		}
		model := strings.TrimSpace(d.Agent.Model)
		if model == "" {
			model = strings.TrimSpace(d.Agent.DefaultModel)
		}
		out = append(out, &Agent{ID: it.MemberID, ChID: ch, Name: name, Model: model, Version: d.Agent.ConfigVersion})
	}
	return out, nil
}

func directChannel(d *AgentDetail) string {
	if d == nil {
		return ""
	}
	for _, ch := range d.Channels {
		if strings.EqualFold(ch.Kind, "direct") && ch.ChID != "" {
			return ch.ChID
		}
	}
	return ""
}

// RemoveAccount 删除账号。
func (p *Pool) RemoveAccount(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, a := range p.accounts {
		if a.ID == id {
			p.accounts = append(p.accounts[:i], p.accounts[i+1:]...)
			_ = p.saveLocked()
			p.logf("[agent] 删除账号 %s（%s）", a.Label, a.ID)
			return true
		}
	}
	return false
}

// SetEnabled 启用 / 禁用账号。
func (p *Pool) SetEnabled(id string, on bool) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, a := range p.accounts {
		if a.ID == id {
			a.Enabled = on
			_ = p.saveLocked()
			return true
		}
	}
	return false
}

// RefreshAccount 清空账号错误并重新发现 Agent（账号/频道变化后手动刷新）。
func (p *Pool) RefreshAccount(ctx context.Context, id string) error {
	p.mu.Lock()
	var acct *Account
	for _, a := range p.accounts {
		if a.ID == id {
			acct = a
			break
		}
	}
	p.mu.Unlock()
	if acct == nil {
		return errors.New("agent: 账号不存在")
	}
	agents, err := discoverAgents(ctx, acct.client)
	if err != nil {
		return err
	}
	p.mu.Lock()
	acct.LastError = ""
	acct.CooldownUntil = time.Time{}
	if len(agents) > 0 {
		acct.Agents = agents
	}
	err = p.saveLocked()
	p.mu.Unlock()
	return err
}

// List 返回全部账号视图（不含 token）。
func (p *Pool) List() []AccountView {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	out := make([]AccountView, 0, len(p.accounts))
	for _, a := range p.accounts {
		out = append(out, p.viewOf(a, now))
	}
	return out
}

func (p *Pool) viewOf(a *Account, now time.Time) AccountView {
	v := AccountView{
		ID: a.ID, Label: a.Label, Enabled: a.Enabled,
		Requests: a.Requests, Errors: a.Errors, LastError: a.LastError,
		Agents: make([]AgentView, 0, len(a.Agents)),
	}
	if !a.Token.Expires.IsZero() {
		v.ExpiresAt = a.Token.Expires.Format(time.RFC3339)
	}
	if !a.LastUsedAt.IsZero() {
		v.LastUsedAt = a.LastUsedAt.Format(time.RFC3339)
	}
	if !a.CreatedAt.IsZero() {
		v.CreatedAt = a.CreatedAt.Format(time.RFC3339)
	}
	if now.Before(a.CooldownUntil) {
		v.CooldownUntil = a.CooldownUntil.Format(time.RFC3339)
	}
	for _, w := range a.Agents {
		av := AgentView{AgentID: w.ID, Name: w.Name, ChID: w.ChID, Model: w.Model, Busy: w.busy, Requests: w.Requests}
		if !w.LastUsed.IsZero() {
			av.LastUsed = w.LastUsed.Format(time.RFC3339)
		}
		v.Agents = append(v.Agents, av)
	}
	return v
}

// Stats 给 /healthz 的摘要。
func (p *Pool) Stats() map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	var accounts, enabled, agents, idle, busy, requests, errorsN int
	var cooling int
	for _, a := range p.accounts {
		accounts++
		if a.Enabled {
			enabled++
		}
		if now.Before(a.CooldownUntil) {
			cooling++
		}
		requests += int(a.Requests)
		errorsN += int(a.Errors)
		for _, w := range a.Agents {
			agents++
			if !a.Enabled || now.Before(a.CooldownUntil) {
				continue
			}
			if w.busy {
				busy++
			} else {
				idle++
			}
		}
	}
	return map[string]any{
		"accounts": accounts, "enabled": enabled, "cooling": cooling,
		"agents": agents, "idle": idle, "busy": busy,
		"requests": requests, "errors": errorsN,
	}
}

// Enabled 报告池里是否有可用账号（至少一个启用账号且带 Agent）。
func (p *Pool) Enabled() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, a := range p.accounts {
		if a.Enabled && len(a.Agents) > 0 && a.client != nil {
			return true
		}
	}
	return false
}

// Models 返回 SophTeam Agent 的模型目录：优先实时（缓存 10 分钟），失败用旧缓存 →
// 内置兜底目录。永不返回空或以网络错误失败（无账号时直接用内置目录）。
func (p *Pool) Models(ctx context.Context) []Model {
	p.mu.Lock()
	if len(p.models) > 0 && time.Since(p.modelsAt) < catalogTTL {
		out := append([]Model(nil), p.models...)
		p.mu.Unlock()
		return out
	}
	var cl *Client
	for _, a := range p.accounts {
		if a.Enabled && a.client != nil && len(a.Agents) > 0 {
			cl = a.client
			break
		}
	}
	p.mu.Unlock()
	if cl == nil {
		return append([]Model(nil), builtinModels...)
	}
	items, err := cl.Models(ctx)
	if err != nil || len(items) == 0 {
		p.mu.Lock()
		old := append([]Model(nil), p.models...)
		p.mu.Unlock()
		if len(old) > 0 {
			return old
		}
		if err != nil {
			p.logf("[agent] 拉取模型目录失败（用内置目录兜底）: %v", err)
		}
		return append([]Model(nil), builtinModels...)
	}
	p.mu.Lock()
	p.models = items
	p.modelsAt = time.Now()
	p.mu.Unlock()
	return append([]Model(nil), items...)
}

// normModelKey 归一化模型名做匹配：小写、去空白、"." / 空格 → "-"、去掉 "model-" 前缀。
func normModelKey(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.ReplaceAll(s, ".", "-")
	s = strings.ReplaceAll(s, " ", "-")
	s = strings.TrimPrefix(s, "model-")
	return s
}

// matchModel 在目录里按 id / display_name / label 匹配模型名（大小写与 . - 归一）。
func matchModel(cat []Model, name string) (Model, bool) {
	key := normModelKey(name)
	if key == "" {
		return Model{}, false
	}
	for _, m := range cat {
		if normModelKey(m.ID) == key || normModelKey(m.DisplayName) == key || normModelKey(m.Label) == key {
			return m, true
		}
	}
	return Model{}, false
}

// ResolveModel 解析请求里的模型名 → 目录条目（找不到 = ErrModelNotFound）。
func (p *Pool) ResolveModel(ctx context.Context, name string) (Model, error) {
	if m, ok := matchModel(p.Models(ctx), name); ok {
		return m, nil
	}
	return Model{}, ErrModelNotFound
}

// ModelName 返回对外展示的模型名（display_name 优先，否则 id）。
func (m Model) Name() string {
	if strings.TrimSpace(m.DisplayName) != "" {
		return strings.TrimSpace(m.DisplayName)
	}
	return m.ID
}

// ChatResult 是一次同步对话的结果。
type ChatResult struct {
	Reply        string
	Model        string // 对外回显的模型名
	ModelID      string
	AccountID    string
	AccountLabel string
	AgentID      string
	AgentName    string
	RunID        string
	Duration     time.Duration
}

// Chat 发一轮对话：解析模型 → 选空闲 Agent →（必要时切模型）→ 发消息 → 轮询运行
// → 取回复文本。调用方用 ctx 控制超时。
func (p *Pool) Chat(ctx context.Context, modelName, prompt string) (*ChatResult, error) {
	m, err := p.ResolveModel(ctx, modelName)
	if err != nil {
		return nil, err
	}
	return p.chatModel(ctx, m, prompt)
}

func (p *Pool) chatModel(ctx context.Context, m Model, prompt string) (res *ChatResult, err error) {
	start := time.Now()
	acct, w, aerr := p.acquire(ctx, m.ID)
	if aerr != nil {
		return nil, aerr
	}
	defer func() { p.finish(acct, w, err, time.Since(start)) }()

	cl := acct.client
	p.mu.Lock()
	chID, curModel, ver := w.ChID, w.Model, w.Version
	p.mu.Unlock()

	if chID == "" || curModel != m.ID {
		if d, e := cl.AgentDetail(ctx, w.ID); e == nil && d != nil {
			if c := directChannel(d); c != "" {
				chID = c
			}
			if dm := strings.TrimSpace(d.Agent.Model); dm != "" {
				curModel = dm
			}
			if d.Agent.ConfigVersion > 0 {
				ver = d.Agent.ConfigVersion
			}
			p.mu.Lock()
			w.ChID, w.Model, w.Version = chID, curModel, ver
			p.mu.Unlock()
		}
	}
	if chID == "" {
		return nil, fmt.Errorf("%w: Agent %s 没有私聊频道", ErrRunFailed, w.Name)
	}
	// 模型不匹配才切模型；响应带新 config_version（乐观锁）。
	if curModel != m.ID || ver == 0 {
		nv, e := cl.SetAgentModel(ctx, p.serverID, w.ID, m.ID, ver)
		if e != nil {
			// version 过期（被别处改过）：取一次最新详情重试。
			if d, e2 := cl.AgentDetail(ctx, w.ID); e2 == nil && d != nil && d.Agent.ConfigVersion > 0 {
				ver = d.Agent.ConfigVersion
				if nv2, e3 := cl.SetAgentModel(ctx, p.serverID, w.ID, m.ID, ver); e3 == nil {
					nv, e = nv2, nil
				}
			}
		}
		if e != nil {
			return nil, e
		}
		p.mu.Lock()
		w.Model = m.ID
		if nv > 0 {
			w.Version = nv
		}
		p.mu.Unlock()
		_ = p.save()
	}

	muid := "mu_" + randHex(16)
	send, err := cl.SendMessage(ctx, chID, prompt, muid)
	if err != nil {
		return nil, err
	}
	runID := send.Turn.ID
	if runID == "" {
		return nil, fmt.Errorf("%w: 发消息未返回 run_id", ErrRunFailed)
	}

	st, err := p.waitRun(ctx, cl, runID)
	if err != nil {
		return nil, err
	}
	if !st.Succeeded() {
		return nil, fmt.Errorf("%w: status=%s", ErrRunFailed, st.Status)
	}
	outID := strings.TrimSpace(st.Output.MessageID)
	if outID == "" {
		return nil, fmt.Errorf("%w: 运行完成但没有输出消息", ErrRunFailed)
	}
	reply, err := p.waitReply(ctx, cl, chID, outID)
	if err != nil {
		return nil, err
	}
	return &ChatResult{
		Reply: reply, Model: m.Name(), ModelID: m.ID,
		AccountID: acct.ID, AccountLabel: acct.Label,
		AgentID: w.ID, AgentName: w.Name, RunID: runID,
		Duration: time.Since(start),
	}, nil
}

// acquire 选一个空闲 Agent 并占位（busy=true）；全忙则在 ctx 内等待。
// 池里完全没有可用工作单元时立即返回 ErrNoCapacity。
func (p *Pool) acquire(ctx context.Context, modelID string) (*Account, *Agent, error) {
	for {
		p.mu.Lock()
		a, w, total := p.acquireLocked(time.Now(), modelID)
		p.mu.Unlock()
		if w != nil {
			return a, w, nil
		}
		if total == 0 {
			return nil, nil, ErrNoCapacity
		}
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// acquireLocked 先找「模型已匹配」的空闲 Agent，找不到再退而求其次选任意空闲 Agent。
func (p *Pool) acquireLocked(now time.Time, modelID string) (*Account, *Agent, int) {
	n := len(p.accounts)
	if n == 0 {
		return nil, nil, 0
	}
	total := 0
	var fbA *Account
	var fbW *Agent
	for i := 0; i < n; i++ {
		a := p.accounts[(p.rr+i)%n]
		if !a.Enabled || a.client == nil || now.Before(a.CooldownUntil) {
			continue
		}
		for _, w := range a.Agents {
			if w.ID == "" {
				continue
			}
			total++
			if w.busy {
				continue
			}
			if w.Model == modelID {
				a2, w2 := p.reserveLocked(a, w, now)
				return a2, w2, total
			}
			if fbW == nil {
				fbA, fbW = a, w
			}
		}
	}
	if fbW != nil {
		a2, w2 := p.reserveLocked(fbA, fbW, now)
		return a2, w2, total
	}
	return nil, nil, total
}

// reserveLocked 在持锁状态下把一个账号/Agent 占住（busy=true），游标移到该账号之后。
func (p *Pool) reserveLocked(a *Account, w *Agent, now time.Time) (*Account, *Agent) {
	w.busy = true
	w.busySince = now
	for i, x := range p.accounts {
		if x == a {
			p.rr = (i + 1) % len(p.accounts)
			break
		}
	}
	return a, w
}

// finish 释放 Agent 占位并记账（成功：Requests+1；失败：Errors+1 与 LastError）。
func (p *Pool) finish(a *Account, w *Agent, err error, dur time.Duration) {
	p.mu.Lock()
	w.busy = false
	w.busySince = time.Time{}
	now := time.Now()
	if err == nil {
		a.Requests++
		w.Requests++
		a.LastUsedAt = now
		w.LastUsed = now
		a.LastError = ""
	} else {
		a.Errors++
		a.LastError = truncStr(err.Error(), 300)
	}
	_ = p.saveLocked()
	label, name := a.Label, w.Name
	p.mu.Unlock()
	if err == nil {
		p.logf("[agent] 完成 account=%s agent=%s dur=%s", label, name, dur.Round(time.Millisecond))
	} else {
		p.logf("[agent] 失败 account=%s agent=%s dur=%s: %v", label, name, dur.Round(time.Millisecond), err)
	}
}

// waitRun 轮询运行状态直到终态（或 ctx 结束）。
func (p *Pool) waitRun(ctx context.Context, cl *Client, runID string) (*RunState, error) {
	first, next := p.pollFirst, p.pollNext
	if first <= 0 {
		first = 400 * time.Millisecond
	}
	if next <= 0 {
		next = 800 * time.Millisecond
	}
	wait := first
	transient := 0
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
		wait = next
		st, err := cl.Run(ctx, runID)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			transient++
			if transient > 6 {
				return nil, err
			}
			continue
		}
		transient = 0
		if st.Terminal() {
			return st, nil
		}
	}
}

// waitReply 在频道消息里找运行输出的那条回复（运行 done 后消息可能稍晚可见，重试几次）。
func (p *Pool) waitReply(ctx context.Context, cl *Client, chID, msgID string) (string, error) {
	gap := p.pollReply
	if gap <= 0 {
		gap = 400 * time.Millisecond
	}
	for i := 0; i < 8; i++ {
		msgs, err := cl.ChannelMessages(ctx, chID, 50)
		if err == nil {
			for _, m := range msgs {
				if m.MessageID == msgID {
					return m.Text, nil
				}
			}
		} else if ctx.Err() != nil {
			return "", ctx.Err()
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(gap):
		}
	}
	return "", fmt.Errorf("%w: 回复消息 %s 未在频道里找到", ErrRunFailed, msgID)
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func truncStr(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
