package welfare

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// ChatFunc 执行一次真实的模型交互；返回 nil 表示这次交互真实发生且成功。
// 交互会话只在 ChatFunc 成功的区间内累计可上报时长。
type ChatFunc func(ctx context.Context, prompt string) error

// Config 福利中心配置。
type Config struct {
	Base      string
	HTTP      *http.Client
	Model     string        // 交互会话使用的模型
	Tick      time.Duration // 交互节拍
	Chunk     int           // 预留：单次上报期望值（秒）
	MaxCredit int           // 单次上报硬上限（秒），防积压后一次性跳变

	AutoCheckIn   bool
	CheckInHour   int // 本地时区整点
	AutoClaim     bool
	ClaimInterval time.Duration

	Now  func() time.Time
	Logf func(string, ...any)
}

// DefaultConfig 默认配置。
func DefaultConfig() Config {
	return Config{
		Base:          DefaultBase,
		Model:         "GLM-5.2",
		Tick:          15 * time.Second,
		Chunk:         30,
		MaxCredit:     120,
		AutoCheckIn:   true,
		CheckInHour:   9,
		AutoClaim:     true,
		ClaimInterval: 30 * time.Minute,
		Now:           time.Now,
		Logf:          func(string, ...any) {},
	}
}

// State 需要跨重启保留的本地状态。会话 token 会随刷新轮换，必须落盘。
type State struct {
	AccessToken   string    `json:"access_token,omitempty"`
	RefreshToken  string    `json:"refresh_token,omitempty"`
	Expires       time.Time `json:"expires,omitempty"`
	LastDailyDate string    `json:"last_daily_date,omitempty"`
	// LastDailyAttempt / DailyFailCount 用于失败重试：只在「全部成功」时推进
	// LastDailyDate，否则按指数退避重试，避免一次网络抖动就整日漏签。
	LastDailyAttempt time.Time         `json:"last_daily_attempt,omitempty"`
	DailyFailCount   int               `json:"daily_fail_count,omitempty"`
	LastCheckInDate  string            `json:"last_check_in_date,omitempty"`
	LastCheckInAt    time.Time         `json:"last_check_in_at,omitempty"`
	LastCheckInTotal int64             `json:"last_check_in_total,omitempty"`
	LastClaimAt      time.Time         `json:"last_claim_at,omitempty"`
	ClaimedTotal     int64             `json:"claimed_total,omitempty"`
	Claimed          map[string]string `json:"claimed,omitempty"` // taskKey -> 领取日期
	Session          *SessionSnapshot  `json:"session,omitempty"`
}

// SessionSnapshot 交互会话的持久化镜像（仅用于重启后展示，不续算）。
type SessionSnapshot struct {
	ID         string    `json:"id"`
	Target     int       `json:"target_sec"`
	Reported   int       `json:"reported_sec"`
	Model      string    `json:"model"`
	StartedAt  time.Time `json:"started_at"`
	Status     string    `json:"status"`
	QuotaToday int       `json:"quota_today"`
	QuotaLimit int       `json:"quota_limit"`
}

// Service 福利中心业务编排。
//
// 并发约定：s.mu 只保护内存状态，绝不在持锁期间发起网络请求。
type Service struct {
	cfg       Config
	client    *Client
	chat      ChatFunc
	statePath string

	mu       sync.Mutex
	state    State
	sess     *session
	cancel   context.CancelFunc
	sessDone chan struct{}

	quotaMu   sync.Mutex
	quotaAt   time.Time
	quotaData ReportResult
}

// New 构造服务。chat 为 nil 时交互会话不可用（其余功能不受影响）。
func New(cfg Config, chat ChatFunc, statePath string) *Service {
	def := DefaultConfig()
	if cfg.Base == "" {
		cfg.Base = def.Base
	}
	if cfg.Model == "" {
		cfg.Model = def.Model
	}
	if cfg.Tick <= 0 {
		cfg.Tick = def.Tick
	}
	if cfg.MaxCredit <= 0 {
		cfg.MaxCredit = def.MaxCredit
	}
	if cfg.ClaimInterval <= 0 {
		cfg.ClaimInterval = def.ClaimInterval
	}
	if cfg.Now == nil {
		cfg.Now = def.Now
	}
	if cfg.Logf == nil {
		cfg.Logf = def.Logf
	}
	s := &Service{cfg: cfg, chat: chat, statePath: statePath, state: State{Claimed: map[string]string{}}}
	s.client = NewClient(cfg.Base, cfg.HTTP)
	s.client.OnRotate = func(access, refresh string, expires time.Time) {
		s.mu.Lock()
		s.state.AccessToken = access
		s.state.RefreshToken = refresh
		s.state.Expires = expires
		s.mu.Unlock()
		_ = s.Save()
	}
	return s
}

// Client 暴露底层客户端（仅用于测试与只读探测）。
func (s *Service) Client() *Client { return s.client }

// HasSession 是否已具备会话凭证。
func (s *Service) HasSession() bool { return s.client.HasSession() }

// Load 读取本地状态。
func (s *Service) Load() error {
	if s.statePath == "" {
		return nil
	}
	buf, err := os.ReadFile(s.statePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	var st State
	if err := json.Unmarshal(buf, &st); err != nil {
		return fmt.Errorf("welfare 状态文件损坏: %w", err)
	}
	if st.Claimed == nil {
		st.Claimed = map[string]string{}
	}
	s.mu.Lock()
	s.state = st
	// 上次进程退出时若会话仍在跑，标记中断：不接受断点续算，避免虚增时长
	if st.Session != nil && st.Session.Status == StatusRunning {
		st.Session.Status = StatusInterrupted
		s.state.Session = st.Session
	}
	access, refresh, expires := st.AccessToken, st.RefreshToken, st.Expires
	s.mu.Unlock()
	s.client.SetTokens(access, refresh, expires)
	return nil
}

// Save 落盘（0600，含会话 token）。
func (s *Service) Save() error {
	if s.statePath == "" {
		return nil
	}
	s.mu.Lock()
	state := s.state
	if s.sess != nil {
		state.Session = s.sess.snapshot()
	}
	buf, err := json.MarshalIndent(state, "", "  ")
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if dir := filepath.Dir(s.statePath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	tmp := s.statePath + ".tmp"
	if err := os.WriteFile(tmp, buf, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.statePath)
}

// SetSession 更新会话凭证并校验一次。
func (s *Service) SetSession(ctx context.Context, access, refresh string) error {
	if access == "" && refresh == "" {
		return errors.New("welfare: access_token 与 refresh_token 至少填一个")
	}
	s.client.SetTokens(access, refresh, time.Time{})
	if _, err := s.client.Snapshot(ctx); err != nil {
		return err
	}
	accessOut, refreshOut, exp := s.client.Tokens()
	s.mu.Lock()
	s.state.AccessToken = accessOut
	s.state.RefreshToken = refreshOut
	s.state.Expires = exp
	s.mu.Unlock()
	return s.Save()
}

// ---- 快照与视图 ----

// SchedulerView 调度状态（面板展示用）。
type SchedulerView struct {
	AutoCheckIn   bool      `json:"auto_check_in"`
	CheckInHour   int       `json:"check_in_hour"`
	AutoClaim     bool      `json:"auto_claim"`
	ClaimInterval int       `json:"claim_interval_sec"`
	LastDailyDate string    `json:"last_daily_date"`
	LastCheckInAt time.Time `json:"last_check_in_at"`
	LastClaimAt   time.Time `json:"last_claim_at"`
	ClaimedTotal  int64     `json:"claimed_total"`
}

// View 面板总览。
type View struct {
	Session   *SessionView  `json:"interact"`
	// WebSession 是「福利 / 账单 / 套餐」共用的那套 Web 会话 JWT 的状态。
	// 与 interact（交互会话）是两回事：前者是登录凭证，后者是上报时长的任务。
	// 面板的「会话凭证」提示读这个字段；缺失时会永远显示「未配置」。
	WebSession WebSessionView `json:"session"`
	Snapshot   *Snapshot      `json:"snapshot"`
	Quota      ReportResult   `json:"quota"`
	Scheduler  SchedulerView  `json:"scheduler"`
	Model      string         `json:"model"`
	UpdatedAt  time.Time      `json:"updated_at"`
}

// WebSessionView Web 会话凭证的可展示状态（不含 token 本身）。
type WebSessionView struct {
	HasAccess  bool      `json:"has_access"`
	HasRefresh bool      `json:"has_refresh"`
	ExpiresAt  time.Time `json:"expires_at,omitzero"`
	AccessTail string    `json:"access_tail,omitempty"`
}

// WebSession 汇总当前会话凭证状态；token 只吐尾 4 位，便于人眼核对。
func (s *Service) WebSession() WebSessionView {
	access, refresh, exp := s.client.Tokens()
	v := WebSessionView{HasAccess: access != "", HasRefresh: refresh != "", ExpiresAt: exp}
	if len(access) > 4 {
		v.AccessTail = access[len(access)-4:]
	}
	return v
}

// Status 拉取上游快照并合并本地状态。
func (s *Service) Status(ctx context.Context) (*View, error) {
	snap, err := s.client.Snapshot(ctx)
	if err != nil {
		return nil, err
	}
	q := s.quotaOrLast(ctx)
	s.mu.Lock()
	sv := SchedulerView{
		AutoCheckIn:   s.cfg.AutoCheckIn,
		CheckInHour:   s.cfg.CheckInHour,
		AutoClaim:     s.cfg.AutoClaim,
		ClaimInterval: int(s.cfg.ClaimInterval.Seconds()),
		LastDailyDate: s.state.LastDailyDate,
		LastCheckInAt: s.state.LastCheckInAt,
		LastClaimAt:   s.state.LastClaimAt,
		ClaimedTotal:  s.state.ClaimedTotal,
	}
	model := s.cfg.Model
	s.mu.Unlock()
	return &View{
		Session:    s.SessionStatus(),
		WebSession: s.WebSession(),
		Snapshot:   snap,
		Quota:      q,
		Scheduler:  sv,
		Model:      model,
		UpdatedAt:  s.cfg.Now(),
	}, nil
}

// quotaOrLast 优先回读上游；失败（例如 10 秒频率限制）时回落到最近一次已知值，
// 避免面板把「已用 140 秒」显示成 0/0。
func (s *Service) quotaOrLast(ctx context.Context) ReportResult {
	q, err := s.quota(ctx, false)
	if err == nil {
		return q
	}
	s.quotaMu.Lock()
	last := s.quotaData
	s.quotaMu.Unlock()
	if last.DailyLimit > 0 {
		return last
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sess != nil {
		return ReportResult{TodayTotal: s.sess.quotaToday, DailyLimit: s.sess.quotaLimit}
	}
	if s.state.Session != nil {
		return ReportResult{TodayTotal: s.state.Session.QuotaToday, DailyLimit: s.state.Session.QuotaLimit}
	}
	return last
}

// quota 读取今日已用交互时长。report(0) 不改变任何状态，只回读计数器。
//
// 上游对 report 有 10 秒频率限制（422「上报过于频繁」），因此：
//   - 结果缓存 60 秒；
//   - 会话运行期间直接返回会话内的实时计数，避免探测请求与真实上报互相挤占额度。
func (s *Service) quota(ctx context.Context, force bool) (ReportResult, error) {
	s.mu.Lock()
	if s.sess != nil && s.sess.status == StatusRunning {
		out := ReportResult{TodayTotal: s.sess.quotaToday, DailyLimit: s.sess.quotaLimit}
		s.mu.Unlock()
		return out, nil
	}
	s.mu.Unlock()

	s.quotaMu.Lock()
	if !force && !s.quotaAt.IsZero() && s.cfg.Now().Sub(s.quotaAt) < time.Minute {
		out := s.quotaData
		s.quotaMu.Unlock()
		return out, nil
	}
	s.quotaMu.Unlock()

	res, err := s.client.ReportInteract(ctx, 0)
	if err != nil {
		return ReportResult{}, err
	}
	s.quotaMu.Lock()
	s.quotaAt = s.cfg.Now()
	s.quotaData = *res
	s.quotaMu.Unlock()
	return *res, nil
}

// ---- 签到 ----

// CheckInOutcome 签到结果。
type CheckInOutcome struct {
	Already bool           `json:"already"`
	Result  *CheckInResult `json:"result,omitempty"`
	At      time.Time      `json:"at"`
}

// CheckIn 签到。今日已签到视为成功（幂等）。
func (s *Service) CheckIn(ctx context.Context) (*CheckInOutcome, error) {
	res, err := s.client.CheckIn(ctx)
	now := s.cfg.Now()
	if err != nil {
		if IsAlreadyCheckedIn(err) {
			s.markCheckIn(now, 0)
			return &CheckInOutcome{Already: true, At: now}, nil
		}
		return nil, err
	}
	s.markCheckIn(now, res.TotalReward)
	s.cfg.Logf("[welfare] 签到成功：+%d tokens（连续 %d 天，里程碑 +%d）",
		res.TotalReward, res.ContinuousDays, res.MilestoneReward)
	return &CheckInOutcome{Result: res, At: now}, nil
}

func (s *Service) markCheckIn(at time.Time, reward int64) {
	s.mu.Lock()
	s.state.LastCheckInDate = at.Format("2006-01-02")
	s.state.LastCheckInAt = at
	if reward > 0 {
		s.state.LastCheckInTotal += reward
	}
	s.mu.Unlock()
	_ = s.Save()
}

// ---- 任务领取 ----

// ClaimOutcome 单个任务的领取结果。
type ClaimOutcome struct {
	TaskKey  string `json:"task_key"`
	TaskName string `json:"task_name"`
	OK       bool   `json:"ok"`
	Tokens   int64  `json:"tokens"`
	Message  string `json:"message,omitempty"`
}

// ClaimAll 领取全部「已完成未领取」的任务奖励。签到/充值类任务不在此伪造。
func (s *Service) ClaimAll(ctx context.Context) ([]ClaimOutcome, error) {
	snap, err := s.client.Snapshot(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]ClaimOutcome, 0, len(snap.Tasks))
	var firstErr error
	for _, t := range snap.Tasks {
		if !t.Claimable() {
			continue
		}
		oc := s.claimOne(ctx, t)
		if !oc.OK && oc.Message != "" && firstErr == nil {
			firstErr = errors.New(oc.Message)
		}
		out = append(out, oc)
	}
	// 无论有没有可领项都要记录时间：否则「当前无奖励可领」会让调度每分钟
	// 重新拉一次快照，白白放大上游调用。
	s.mu.Lock()
	s.state.LastClaimAt = s.cfg.Now()
	s.mu.Unlock()
	_ = s.Save()
	return out, firstErr
}

// ClaimTask 领取指定任务。
func (s *Service) ClaimTask(ctx context.Context, taskKey string) (*ClaimOutcome, error) {
	snap, err := s.client.Snapshot(ctx)
	if err != nil {
		return nil, err
	}
	for _, t := range snap.Tasks {
		if t.Key != taskKey {
			continue
		}
		if !t.Claimable() {
			return &ClaimOutcome{TaskKey: t.Key, TaskName: t.Name, OK: false, Message: claimReason(t)}, nil
		}
		oc := s.claimOne(ctx, t)
		_ = s.Save()
		return &oc, nil
	}
	return nil, fmt.Errorf("welfare: 任务 %s 不存在", taskKey)
}

func claimReason(t Task) string {
	switch {
	case t.Rewarded:
		return "已领取"
	case !t.Completed:
		return "任务未完成"
	default:
		return "不可领取"
	}
}

func (s *Service) claimOne(ctx context.Context, t Task) ClaimOutcome {
	oc := ClaimOutcome{TaskKey: t.Key, TaskName: t.Name}
	err := s.client.ClaimTask(ctx, t.Key)
	if err != nil {
		switch {
		case IsAlreadyClaimed(err):
			oc.Message = "已领取"
		case IsNotComplete(err):
			oc.Message = "任务未完成"
		default:
			oc.Message = err.Error()
		}
		return oc
	}
	oc.OK = true
	oc.Tokens = t.RewardTokens
	s.mu.Lock()
	s.state.ClaimedTotal += t.RewardTokens
	if s.state.Claimed == nil {
		s.state.Claimed = map[string]string{}
	}
	s.state.Claimed[t.Key] = s.cfg.Now().Format("2006-01-02")
	s.mu.Unlock()
	s.cfg.Logf("[welfare] 领取任务奖励：%s +%d tokens", t.Name, t.RewardTokens)
	return oc
}

// ---- 每日例行 ----

// DailyOutcome 每日例行结果。
type DailyOutcome struct {
	Date    string          `json:"date"`
	CheckIn *CheckInOutcome `json:"check_in,omitempty"`
	Claimed []ClaimOutcome  `json:"claimed,omitempty"`
	Errors  []string        `json:"errors,omitempty"`
	At      time.Time       `json:"at"`
}

// RunDaily 执行「签到 + 领取全部可领取奖励」。
func (s *Service) RunDaily(ctx context.Context) *DailyOutcome {
	now := s.cfg.Now()
	out := &DailyOutcome{Date: now.Format("2006-01-02"), At: now}
	if oc, err := s.CheckIn(ctx); err != nil {
		out.Errors = append(out.Errors, "签到失败: "+err.Error())
	} else {
		out.CheckIn = oc
	}
	if claims, err := s.ClaimAll(ctx); err != nil {
		out.Errors = append(out.Errors, "领取失败: "+err.Error())
	} else {
		out.Claimed = claims
	}
	s.mu.Lock()
	s.state.LastDailyAttempt = now
	if len(out.Errors) == 0 {
		s.state.LastDailyDate = out.Date
		s.state.DailyFailCount = 0
	} else {
		// 失败不推进 LastDailyDate：否则当天再也不会重试，一次失败等于漏签一天。
		s.state.DailyFailCount++
	}
	s.mu.Unlock()
	_ = s.Save()
	return out
}

// RunScheduler 后台调度：到点签到、周期性领取、以及跨日补跑。
func (s *Service) RunScheduler(ctx context.Context) {
	if !s.cfg.AutoCheckIn && !s.cfg.AutoClaim {
		return
	}
	s.tickScheduler(ctx)
	tk := time.NewTicker(time.Minute)
	defer tk.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
			s.tickScheduler(ctx)
		}
	}
}

// dailyDue 判断每日例行是否该跑，含失败退避。
//
// 退避序列 1,2,4,8,16,32 分钟封顶：没有退避的话每个 tick 都会重打上游，
// 上游限流时反而更难恢复；而完全不重试则一次抖动就漏签一整天。
func (s *Service) dailyDue(now time.Time) bool {
	if !s.cfg.AutoCheckIn {
		return false
	}
	s.mu.Lock()
	lastDaily := s.state.LastDailyDate
	attempt, fails := s.state.LastDailyAttempt, s.state.DailyFailCount
	s.mu.Unlock()

	if lastDaily == now.Format("2006-01-02") {
		return false
	}
	if now.Hour() < s.cfg.CheckInHour {
		return false
	}
	if fails > 0 && !attempt.IsZero() {
		shift := fails - 1
		if shift > 5 {
			shift = 5
		}
		if now.Sub(attempt) < time.Duration(1<<shift)*time.Minute {
			return false
		}
	}
	return true
}

func (s *Service) tickScheduler(ctx context.Context) {
	if !s.HasSession() {
		return
	}
	now := s.cfg.Now()
	today := now.Format("2006-01-02")

	s.mu.Lock()
	lastDaily := s.state.LastDailyDate
	lastClaim := s.state.LastClaimAt
	s.mu.Unlock()

	dueDaily := s.cfg.AutoCheckIn && lastDaily != today && now.Hour() >= s.cfg.CheckInHour
	// 失败退避：1,2,4,8,16,32 分钟封顶。没有退避的话每个 tick 都会重打上游，
	// 上游限流时反而更难恢复。
	if dueDaily {
		s.mu.Lock()
		attempt, fails := s.state.LastDailyAttempt, s.state.DailyFailCount
		s.mu.Unlock()
		if fails > 0 && !attempt.IsZero() {
			shift := fails - 1
			if shift > 5 {
				shift = 5
			}
			if now.Sub(attempt) < time.Duration(1<<shift)*time.Minute {
				dueDaily = false
			}
		}
	}
	dueClaim := s.cfg.AutoClaim && (lastClaim.IsZero() || now.Sub(lastClaim) >= s.cfg.ClaimInterval)

	if !dueDaily && !dueClaim {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()

	if dueDaily {
		out := s.RunDaily(cctx)
		if len(out.Errors) > 0 {
			s.cfg.Logf("[welfare] 每日例行存在错误（将退避重试）: %v", out.Errors)
			return
		}
		// 签到成功不 return：同一次 tick 里顺手把可领取的奖励也领了，
		// 否则当天的领取要等下一个 ClaimInterval。
	}
	if claims, err := s.ClaimAll(cctx); err != nil {
		s.cfg.Logf("[welfare] 自动领取失败: %v", err)
	} else if len(claims) > 0 {
		s.cfg.Logf("[welfare] 自动领取 %d 个任务奖励", len(claims))
	}
}

// ---- 交互会话 ----

// 会话状态。
const (
	StatusRunning     = "running"
	StatusDone        = "done"
	StatusStopped     = "stopped"
	StatusInterrupted = "interrupted"
	StatusFailed      = "failed"
	StatusQuotaOut    = "quota_exhausted"
)

// SessionView 交互会话快照。
type SessionView struct {
	ID           string    `json:"id"`
	Status       string    `json:"status"`
	TargetSec    int       `json:"target_sec"`
	ReportedSec  int       `json:"reported_sec"`
	RemainingSec int       `json:"remaining_sec"`
	ElapsedSec   int       `json:"elapsed_sec"`
	Chats        int64     `json:"chats"`
	ChatFails    int64     `json:"chat_fails"`
	Model        string    `json:"model"`
	StartedAt    time.Time `json:"started_at"`
	UpdatedAt    time.Time `json:"updated_at"`
	LastError    string    `json:"last_error,omitempty"`
	QuotaToday   int       `json:"quota_today"`
	QuotaLimit   int       `json:"quota_limit"`
}

type session struct {
	id           string
	target       int
	model        string
	startedAt    time.Time
	reported     int
	reportedUpTo time.Time
	chats        int64
	chatFails    int64
	status       string
	lastErr      string
	quotaToday   int
	quotaLimit   int
	updatedAt    time.Time

	promptIdx   int
	zeroAccepts int
}

func (ss *session) snapshot() *SessionSnapshot {
	return &SessionSnapshot{
		ID: ss.id, Target: ss.target, Reported: ss.reported, Model: ss.model,
		StartedAt: ss.startedAt, Status: ss.status,
		QuotaToday: ss.quotaToday, QuotaLimit: ss.quotaLimit,
	}
}

// SessionStatus 当前（或最近一次）交互会话。
func (s *Service) SessionStatus() *SessionView {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sess != nil {
		return s.viewOf(s.sess)
	}
	if s.state.Session == nil {
		return nil
	}
	st := s.state.Session
	return &SessionView{
		ID: st.ID, Status: st.Status, TargetSec: st.Target, ReportedSec: st.Reported,
		RemainingSec: maxInt(st.Target-st.Reported, 0), Model: st.Model, StartedAt: st.StartedAt,
		UpdatedAt: st.StartedAt, QuotaToday: st.QuotaToday, QuotaLimit: st.QuotaLimit,
	}
}

func (s *Service) viewOf(ss *session) *SessionView {
	return &SessionView{
		ID: ss.id, Status: ss.status, TargetSec: ss.target, ReportedSec: ss.reported,
		RemainingSec: maxInt(ss.target-ss.reported, 0),
		ElapsedSec:   int(s.cfg.Now().Sub(ss.startedAt).Seconds()),
		Chats:        ss.chats, ChatFails: ss.chatFails, Model: ss.model,
		StartedAt: ss.startedAt, UpdatedAt: ss.updatedAt, LastError: ss.lastErr,
		QuotaToday: ss.quotaToday, QuotaLimit: ss.quotaLimit,
	}
}

// StartInteract 启动一次真实交互会话，按真实墙钟时长满足任务。
//
// 设计约束（不可放宽）：上报秒数只能来自「ChatFunc 成功」的墙钟区间，
// 且累计上报永不超过 startedAt 至今的真实秒数。
func (s *Service) StartInteract(ctx context.Context, targetSec int, model string) (*SessionView, error) {
	if s.chat == nil {
		return nil, errors.New("welfare: 未配置交互执行器（没有可用账号池）")
	}
	if targetSec < 60 {
		return nil, errors.New("welfare: 目标时长至少 60 秒")
	}
	if targetSec > 7200 {
		targetSec = 7200
	}
	if model == "" {
		model = s.cfg.Model
	}

	s.mu.Lock()
	if s.sess != nil && s.sess.status == StatusRunning {
		v := s.viewOf(s.sess)
		s.mu.Unlock()
		return v, errors.New("welfare: 已有交互会话在运行")
	}
	s.mu.Unlock()

	q, err := s.quota(ctx, false)
	if err != nil {
		// 配额探测失败（常见于 10 秒上报频率限制）不应阻断启动：
		// 首拍上报的回执里会带回 todayTotal / dailyLimit，届时同样能守住日上限。
		s.cfg.Logf("[welfare] 配额探测失败，按未知上限启动: %v", err)
		q = ReportResult{}
	}
	if q.DailyLimit > 0 && q.TodayTotal >= q.DailyLimit {
		return nil, fmt.Errorf("welfare: 今日交互时长已达上限（%d/%d 秒）", q.TodayTotal, q.DailyLimit)
	}

	now := s.cfg.Now()
	ss := &session{
		id: fmt.Sprintf("it-%d", now.Unix()), target: targetSec, model: model,
		startedAt: now, reportedUpTo: now, status: StatusRunning,
		quotaToday: q.TodayTotal, quotaLimit: q.DailyLimit, updatedAt: now,
	}
	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	s.mu.Lock()
	s.sess = ss
	s.cancel = cancel
	s.sessDone = done
	s.mu.Unlock()
	_ = s.Save()

	go s.runSession(runCtx, ss, done)
	return s.SessionStatus(), nil
}

// StopInteract 手动结束交互会话。
func (s *Service) StopInteract() {
	s.mu.Lock()
	cancel := s.cancel
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// Stop 服务退出时收尾。
func (s *Service) Stop() {
	s.StopInteract()
	s.mu.Lock()
	done := s.sessDone
	s.mu.Unlock()
	if done != nil {
		select {
		case <-done:
		case <-time.After(3 * time.Second):
		}
	}
	_ = s.Save()
}

func (s *Service) runSession(ctx context.Context, ss *session, done chan struct{}) {
	defer close(done)
	tk := time.NewTicker(s.cfg.Tick)
	defer tk.Stop()
	for {
		select {
		case <-ctx.Done():
			s.finish(ss, StatusStopped)
			return
		case <-tk.C:
		}
		cont, status := s.step(ctx, ss)
		if !cont {
			s.finish(ss, status)
			return
		}
	}
}

// step 执行一拍：先真实交互，再只按「真实发生且成功」的墙钟时长上报。
//
// 记账不变式：
//  1. 只有 chat 成功后才可能有可上报时长；
//  2. chat 失败会把 reportedUpTo 重置到当前时刻，失败区间永久作废；
//  3. reportedUpTo 只按服务端 accepted 秒数推进，因此
//     reported ≤ (now - startedAt)，永不虚报。
func (s *Service) step(ctx context.Context, ss *session) (bool, string) {
	s.mu.Lock()
	target, reported := ss.target, ss.reported
	idx := ss.promptIdx
	ss.promptIdx++
	s.mu.Unlock()
	if reported >= target {
		return false, StatusDone
	}

	prompt := defaultPrompts[idx%len(defaultPrompts)]
	cctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	err := s.chat(cctx, prompt)
	cancel()
	if ctx.Err() != nil {
		return false, StatusStopped
	}
	now := s.cfg.Now()

	if err != nil {
		s.mu.Lock()
		ss.chatFails++
		ss.lastErr = err.Error()
		ss.reportedUpTo = now // 该区间没有真实交互，永久作废
		ss.updatedAt = now
		s.mu.Unlock()
		return true, ""
	}

	s.mu.Lock()
	ss.chats++
	ss.updatedAt = now
	credit := int(now.Sub(ss.reportedUpTo).Seconds())
	if credit > s.cfg.MaxCredit {
		credit = s.cfg.MaxCredit
	}
	if remain := ss.target - ss.reported; credit > remain {
		credit = remain
	}
	if ss.quotaLimit > 0 {
		if remain := ss.quotaLimit - ss.quotaToday; credit > remain {
			credit = remain
		}
	}
	s.mu.Unlock()

	if credit <= 0 {
		return true, ""
	}

	res, err := s.client.ReportInteract(ctx, credit)
	if err != nil {
		// 上报失败：不推进 reportedUpTo，下一拍带同一段真实时长重试
		s.mu.Lock()
		ss.lastErr = "上报失败: " + err.Error()
		s.mu.Unlock()
		return true, ""
	}

	accepted := res.Accepted
	if accepted > credit {
		accepted = credit
	}
	if accepted < 0 {
		accepted = 0
	}

	s.mu.Lock()
	ss.reported += accepted
	ss.quotaToday = res.TodayTotal
	ss.quotaLimit = res.DailyLimit
	ss.reportedUpTo = ss.reportedUpTo.Add(time.Duration(accepted) * time.Second)
	ss.updatedAt = s.cfg.Now()
	reportedNow := ss.reported
	s.mu.Unlock()

	fail := false
	s.mu.Lock()
	if accepted == 0 {
		ss.zeroAccepts++
		fail = ss.zeroAccepts >= 3
	} else {
		ss.zeroAccepts = 0
	}
	s.mu.Unlock()
	if fail {
		return false, StatusFailed
	}

	if res.DailyLimit > 0 && res.TodayTotal >= res.DailyLimit {
		return false, StatusQuotaOut
	}
	if reportedNow >= target {
		return false, StatusDone
	}
	return true, ""
}

func (s *Service) finish(ss *session, status string) {
	s.mu.Lock()
	ss.status = status
	ss.updatedAt = s.cfg.Now()
	view := s.viewOf(ss)
	s.cancel = nil
	s.mu.Unlock()

	s.cfg.Logf("[welfare] 交互会话结束：%s，已上报 %d 秒（目标 %d 秒，真实调用 %d 次，失败 %d 次）",
		status, view.ReportedSec, view.TargetSec, view.Chats, view.ChatFails)
	_ = s.Save()
}

// ---- 邀请 ----

// InviteView 邀请页聚合数据。
type InviteView struct {
	Code   *InviteCode       `json:"code,omitempty"`
	Stats  *InviteStats      `json:"stats,omitempty"`
	Users  *InviteList       `json:"users,omitempty"`
	Bind   *BindStatus       `json:"bind,omitempty"`
	Errors map[string]string `json:"errors,omitempty"`
}

// Invite 拉取邀请码 / 统计 / 列表 / 绑码状态，局部失败不影响其余字段。
func (s *Service) Invite(ctx context.Context, pageNum, pageSize int) *InviteView {
	out := &InviteView{Errors: map[string]string{}}
	if code, err := s.client.InviteCode(ctx); err != nil {
		out.Errors["code"] = err.Error()
	} else {
		out.Code = code
	}
	if st, err := s.client.InviteStatistics(ctx); err != nil {
		out.Errors["stats"] = err.Error()
	} else {
		out.Stats = st
	}
	if users, err := s.client.InviteUsers(ctx, pageNum, pageSize); err != nil {
		out.Errors["users"] = err.Error()
	} else {
		out.Users = users
	}
	if bind, err := s.client.BindStatus(ctx); err != nil {
		out.Errors["bind"] = err.Error()
	} else {
		out.Bind = bind
	}
	if len(out.Errors) == 0 {
		out.Errors = nil
	}
	return out
}

// BindInviteCode 绑定邀请码（账号级不可逆动作，需显式调用）。
func (s *Service) BindInviteCode(ctx context.Context, code string) error {
	if code == "" {
		return errors.New("welfare: 邀请码不能为空")
	}
	return s.client.BindInviteCode(ctx, code)
}

// Transactions 福利 token 流水。
func (s *Service) Transactions(ctx context.Context, page, size int) ([]map[string]any, error) {
	return s.client.Transactions(ctx, page, size)
}

// ClaimedTasks 已领取任务台账（本地记录，便于对账）。
func (s *Service) ClaimedTasks() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]string, len(s.state.Claimed))
	keys := make([]string, 0, len(s.state.Claimed))
	for k := range s.state.Claimed {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out[k] = s.state.Claimed[k]
	}
	return out
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// defaultPrompts 交互会话的轮换提示词：短、低 token 成本、语义正常。
var defaultPrompts = []string{
	"用一句话解释什么是二分查找。",
	"用一句话说明 TCP 三次握手的作用。",
	"给出一个 Python 字典推导式的单行例子。",
	"用一句话解释什么是幂等。",
	"用一句话说明缓存穿透与缓存雪崩的区别。",
	"用一句话解释 CAP 定理。",
	"用一句话说明数据库索引为什么会失效。",
	"用一句话解释什么是背压（backpressure）。",
}
