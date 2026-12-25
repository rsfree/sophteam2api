package welfare

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Config 福利中心配置（签到 + 领奖 + 提现）。
type Config struct {
	Base string
	HTTP *http.Client

	AutoCheckIn   bool
	CheckInHour   int // 本地时区整点
	AutoClaim     bool
	ClaimInterval time.Duration
	// AutoWithdraw 调度里自动把福利 token 全部提现到组织余额（500,000 tokens = ¥1，
	// 不可逆；只在快照余额 > 0 时才调用上游提现接口）。
	AutoWithdraw bool

	Now  func() time.Time
	Logf func(string, ...any)
}

// DefaultConfig 默认配置：每天 9 点自动签到，每 30 分钟自动领奖，自动提现。
func DefaultConfig() Config {
	return Config{
		Base:          DefaultBase,
		AutoCheckIn:   true,
		CheckInHour:   9,
		AutoClaim:     true,
		ClaimInterval: 30 * time.Minute,
		AutoWithdraw:  true,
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
	// 提现记录（全部提现到组织余额）。
	LastWithdrawAt   time.Time `json:"last_withdraw_at,omitempty"`
	LastWithdrawDate string    `json:"last_withdraw_date,omitempty"`
	WithdrawnTokens  int64     `json:"withdrawn_tokens,omitempty"`
	WithdrawnCny     float64   `json:"withdrawn_cny,omitempty"`
}

// Service 福利中心业务编排。
//
// 并发约定：s.mu 只保护内存状态，绝不在持锁期间发起网络请求。
type Service struct {
	cfg       Config
	client    *Client
	statePath string

	mu    sync.Mutex
	state State

	// opMu 串行化「签到 / 领奖 / 提现」三类写操作：调度 tick 与面板手动按钮可能同时
	// 触发，串行后不会出现「两次签到」「提现与领奖交错」之类的并发问题。
	opMu sync.Mutex
}

// New 构造服务。
func New(cfg Config, statePath string) *Service {
	def := DefaultConfig()
	if cfg.Base == "" {
		cfg.Base = def.Base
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
	s := &Service{cfg: cfg, statePath: statePath, state: State{Claimed: map[string]string{}}}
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
	buf, err := json.MarshalIndent(s.state, "", "  ")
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

// SetSession 更新会话凭证并用一次只读快照校验：校验通过才落盘；失败则恢复原凭证
// （不能把正在工作的会话覆盖成无效值）。expires 为空时按未过期处理（刷新后由上游回填）。
func (s *Service) SetSession(ctx context.Context, access, refresh string, expires time.Time) error {
	if access == "" && refresh == "" {
		return errors.New("welfare: access_token 与 refresh_token 至少填一个")
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	oldAccess, oldRefresh, oldExp := s.client.Tokens()
	s.client.SetTokens(access, refresh, expires)
	if _, err := s.client.Snapshot(ctx); err != nil {
		s.client.SetTokens(oldAccess, oldRefresh, oldExp)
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

// ---- 视图 ----

// SchedulerView 调度与累计状态（面板展示用）。
type SchedulerView struct {
	AutoCheckIn     bool      `json:"auto_check_in"`
	CheckInHour     int       `json:"check_in_hour"`
	AutoClaim       bool      `json:"auto_claim"`
	ClaimInterval   int       `json:"claim_interval_sec"`
	AutoWithdraw    bool      `json:"auto_withdraw"`
	LastDailyDate   string    `json:"last_daily_date"`
	LastCheckInAt   time.Time `json:"last_check_in_at"`
	LastClaimAt     time.Time `json:"last_claim_at"`
	ClaimedTotal    int64     `json:"claimed_total"`
	LastWithdrawAt  time.Time `json:"last_withdraw_at"`
	WithdrawnTokens int64     `json:"withdrawn_tokens"`
	WithdrawnCny    float64   `json:"withdrawn_cny"`
}

// View 面板总览。
type View struct {
	WebSession WebSessionView `json:"session"`
	Snapshot   *Snapshot      `json:"snapshot"`
	Scheduler  SchedulerView  `json:"scheduler"`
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
	s.mu.Lock()
	sv := SchedulerView{
		AutoCheckIn:     s.cfg.AutoCheckIn,
		CheckInHour:     s.cfg.CheckInHour,
		AutoClaim:       s.cfg.AutoClaim,
		ClaimInterval:   int(s.cfg.ClaimInterval.Seconds()),
		AutoWithdraw:    s.cfg.AutoWithdraw,
		LastDailyDate:   s.state.LastDailyDate,
		LastCheckInAt:   s.state.LastCheckInAt,
		LastClaimAt:     s.state.LastClaimAt,
		ClaimedTotal:    s.state.ClaimedTotal,
		LastWithdrawAt:  s.state.LastWithdrawAt,
		WithdrawnTokens: s.state.WithdrawnTokens,
		WithdrawnCny:    s.state.WithdrawnCny,
	}
	s.mu.Unlock()
	return &View{
		WebSession: s.WebSession(),
		Snapshot:   snap,
		Scheduler:  sv,
		UpdatedAt:  s.cfg.Now(),
	}, nil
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
	s.opMu.Lock()
	defer s.opMu.Unlock()
	return s.checkInLocked(ctx)
}

func (s *Service) checkInLocked(ctx context.Context) (*CheckInOutcome, error) {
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
	s.opMu.Lock()
	defer s.opMu.Unlock()
	return s.claimAllLocked(ctx)
}

func (s *Service) claimAllLocked(ctx context.Context) ([]ClaimOutcome, error) {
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
	s.opMu.Lock()
	defer s.opMu.Unlock()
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

// ---- 提现 ----

// WithdrawOutcome 提现结果。Reason="zero" 表示快照余额为 0、未调用上游。
type WithdrawOutcome struct {
	OK     bool            `json:"ok"`
	Reason string          `json:"reason,omitempty"`
	Result *WithdrawResult `json:"result,omitempty"`
	At     time.Time       `json:"at"`
}

// WithdrawIfAny 余额 > 0 时全部提现到组织余额（不可逆）。
//
// 先读一次快照确认余额：为 0 时不调用上游提现接口（既避免无意义写操作，也避免
// 空 body 在余额为 0 时返回的业务错误被当成失败反复重试）。成功即累计到本地状态。
func (s *Service) WithdrawIfAny(ctx context.Context) (*WithdrawOutcome, error) {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	return s.withdrawIfAnyLocked(ctx)
}

func (s *Service) withdrawIfAnyLocked(ctx context.Context) (*WithdrawOutcome, error) {
	snap, err := s.client.Snapshot(ctx)
	if err != nil {
		return nil, err
	}
	now := s.cfg.Now()
	if snap.Balance <= 0 {
		return &WithdrawOutcome{OK: false, Reason: "zero", At: now}, nil
	}
	res, err := s.client.Withdraw(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.state.LastWithdrawAt = now
	s.state.LastWithdrawDate = now.Format("2006-01-02")
	s.state.WithdrawnTokens += res.TokensWithdrawn
	s.state.WithdrawnCny += res.CnyAmount
	s.mu.Unlock()
	_ = s.Save()
	s.cfg.Logf("[welfare] 提现 %d tokens → ¥%.4f（余额 %d，组织余额 ¥%.2f）",
		res.TokensWithdrawn, res.CnyAmount, res.TokenBalanceAfter, res.CnyBalanceAfter)
	return &WithdrawOutcome{OK: true, Result: res, At: now}, nil
}

// ---- 每日例行 ----

// DailyOutcome 每日例行结果。
type DailyOutcome struct {
	Date     string           `json:"date"`
	CheckIn  *CheckInOutcome  `json:"check_in,omitempty"`
	Claimed  []ClaimOutcome   `json:"claimed,omitempty"`
	Withdraw *WithdrawOutcome `json:"withdraw,omitempty"`
	Errors   []string         `json:"errors,omitempty"`
	At       time.Time        `json:"at"`
}

// RunDaily 执行「签到 + 领取全部可领取奖励 + 提现到余额」。
func (s *Service) RunDaily(ctx context.Context) *DailyOutcome {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	return s.runDailyLocked(ctx)
}

func (s *Service) runDailyLocked(ctx context.Context) *DailyOutcome {
	now := s.cfg.Now()
	out := &DailyOutcome{Date: now.Format("2006-01-02"), At: now}
	if oc, err := s.checkInLocked(ctx); err != nil {
		out.Errors = append(out.Errors, "签到失败: "+err.Error())
	} else {
		out.CheckIn = oc
	}
	if claims, err := s.claimAllLocked(ctx); err != nil {
		out.Errors = append(out.Errors, "领取失败: "+err.Error())
	} else {
		out.Claimed = claims
	}
	if wo, err := s.withdrawIfAnyLocked(ctx); err != nil {
		out.Errors = append(out.Errors, "提现失败: "+err.Error())
	} else {
		out.Withdraw = wo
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

// RunScheduler 后台调度：到点签到 + 领奖 + 提现、周期性领取/提现、以及跨日补跑。
func (s *Service) RunScheduler(ctx context.Context) {
	if !s.cfg.AutoCheckIn && !s.cfg.AutoClaim && !s.cfg.AutoWithdraw {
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
	s.mu.Lock()
	lastClaim := s.state.LastClaimAt
	s.mu.Unlock()

	dueDaily := s.dailyDue(now)
	dueClaim := s.cfg.AutoClaim && (lastClaim.IsZero() || now.Sub(lastClaim) >= s.cfg.ClaimInterval)
	if !dueDaily && !dueClaim {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()

	s.opMu.Lock()
	defer s.opMu.Unlock()
	if dueDaily {
		out := s.runDailyLocked(cctx)
		if len(out.Errors) > 0 {
			s.cfg.Logf("[welfare] 每日例行存在错误（将退避重试）: %v", out.Errors)
		}
		return // RunDaily 已包含签到、领取与提现
	}
	if claims, err := s.claimAllLocked(cctx); err != nil {
		s.cfg.Logf("[welfare] 自动领取失败: %v", err)
	} else if len(claims) > 0 {
		n := 0
		for _, c := range claims {
			if c.OK {
				n++
			}
		}
		s.cfg.Logf("[welfare] 自动领取 %d/%d 个任务奖励", n, len(claims))
	}
	if s.cfg.AutoWithdraw {
		if _, err := s.withdrawIfAnyLocked(cctx); err != nil {
			s.cfg.Logf("[welfare] 自动提现失败: %v", err)
		}
	}
}
