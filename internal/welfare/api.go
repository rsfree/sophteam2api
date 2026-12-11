package welfare

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// 上游业务路径（均在 /api 前缀下）。
const (
	pathWelfare      = "/api/sys/checkin/welfare"
	pathCheckIn      = "/api/sys/checkin/do"
	pathTaskClaim    = "/api/sys/checkin/task/claim"
	pathInteract     = "/api/sys/checkin/interact/report"
	pathTransactions = "/api/sys/checkin/token/transactions"
	pathInviteCode   = "/api/sys/user/invite/code"
	pathInviteStats  = "/api/sys/user/invite/statistics/info"
	pathInviteList   = "/api/sys/user/invite/list"
	pathBindJudge    = "/api/sys/user/invite/code/bind/judge"
	pathBindCode     = "/api/sys/user/invite/code/bind"
)

// Task 每日任务。threshold / progress 单位为秒（INTERACT）或分（RECHARGE）。
type Task struct {
	Key          string `json:"key"`
	Name         string `json:"name"`
	Type         string `json:"type"`
	Threshold    int    `json:"threshold"`
	Progress     int    `json:"progress"`
	Completed    bool   `json:"completed"`
	Rewarded     bool   `json:"rewarded"`
	RewardTokens int64  `json:"reward_tokens"`
}

// Claimable 已达成但未领取。
func (t Task) Claimable() bool { return t.Completed && !t.Rewarded }

// Milestone 连续签到里程碑。
type Milestone struct {
	Days    int   `json:"days"`
	Reward  int64 `json:"reward"`
	Remain  int   `json:"remain_days"`
	Reached bool  `json:"reached"`
}

// CalendarDay 月历格子。
type CalendarDay struct {
	Date      string `json:"date"`
	CheckedIn bool   `json:"checked_in"`
	Reward    *int64 `json:"reward"`
}

// Snapshot 福利中心全量快照。
type Snapshot struct {
	TodayCheckedIn   bool          `json:"today_checked_in"`
	ContinuousDays   int           `json:"continuous_days"`
	TotalCheckInDays int           `json:"total_check_in_days"`
	LastCheckInDate  string        `json:"last_check_in_date"`
	Balance          int64         `json:"balance"`
	TotalEarned      int64         `json:"total_earned"`
	TotalWithdrawn   int64         `json:"total_withdrawn"`
	TodayReward      int64         `json:"today_reward"`
	TodayMilestone   int64         `json:"today_milestone"`
	NextMilestone    Milestone     `json:"next_milestone"`
	Calendar         []CalendarDay `json:"calendar"`
	Tasks            []Task        `json:"tasks"`
}

// Claimable 汇总可领取任务。
func (s *Snapshot) Claimable() []Task {
	out := make([]Task, 0, len(s.Tasks))
	for _, t := range s.Tasks {
		if t.Claimable() {
			out = append(out, t)
		}
	}
	return out
}

// CheckInResult 签到结果。
type CheckInResult struct {
	Date            string    `json:"date"`
	DailyReward     int64     `json:"daily_reward"`
	MilestoneReward int64     `json:"milestone_reward"`
	TotalReward     int64     `json:"total_reward"`
	ContinuousDays  int       `json:"continuous_days"`
	Balance         int64     `json:"balance"`
	NextMilestone   Milestone `json:"next_milestone"`
}

// ReportResult 交互时长上报回执。Accepted 为服务端实际接受秒数，
// 可能小于上报值（日上限或单次限流），必须按 Accepted 记账。
type ReportResult struct {
	TodayTotal int `json:"today_total"`
	DailyLimit int `json:"daily_limit"`
	Accepted   int `json:"accepted"`
}

// InviteCode 邀请码。
type InviteCode struct {
	Code string `json:"code"`
	URL  string `json:"url"`
}

// InviteStats 邀请统计。
type InviteStats struct {
	TotalCount    int     `json:"total_count"`
	MonthCount    int     `json:"month_count"`
	RechargeCount int     `json:"recharge_count"`
	TotalReward   float64 `json:"total_reward"`
	CurrentReward float64 `json:"current_reward"`
}

// InviteList 受邀用户列表（结构由上游决定，原样透出）。
type InviteList struct {
	Total int              `json:"total"`
	List  []map[string]any `json:"list"`
}

// BindStatus 当前账号的邀请码绑定状态。
type BindStatus struct {
	Bound  bool   `json:"bound"`
	Code   string `json:"code"`
	Judge  any    `json:"judge,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// ---- 原始响应结构（camelCase，仅内部使用）----

type rawTask struct {
	TaskKey         string `json:"taskKey"`
	TaskName        string `json:"taskName"`
	TaskType        string `json:"taskType"`
	Threshold       int    `json:"threshold"`
	CurrentProgress int    `json:"currentProgress"`
	Completed       bool   `json:"completed"`
	Rewarded        bool   `json:"rewarded"`
	RewardTokens    int64  `json:"rewardTokens"`
}

type rawMilestone struct {
	Days         int   `json:"days"`
	Reward       int64 `json:"reward"`
	RemainingDay int   `json:"remainingDays"`
}

type rawWelfare struct {
	CheckIn struct {
		TokenBalance      int64  `json:"tokenBalance"`
		TotalEarned       int64  `json:"totalEarned"`
		TotalWithdrawn    int64  `json:"totalWithdrawn"`
		TodayCheckedIn    bool   `json:"todayCheckedIn"`
		CurrentContinuous int    `json:"currentContinuousDays"`
		TotalCheckInDays  int    `json:"totalCheckInDays"`
		LastCheckInDate   string `json:"lastCheckInDate"`
		TodayPotential    struct {
			DailyReward     int64 `json:"dailyReward"`
			MilestoneReward int64 `json:"milestoneReward"`
		} `json:"todayPotentialReward"`
		NextMilestone   rawMilestone `json:"nextMilestone"`
		MonthlyCalendar []struct {
			Date      string `json:"date"`
			CheckedIn bool   `json:"checkedIn"`
			Reward    *int64 `json:"reward"`
		} `json:"monthlyCalendar"`
	} `json:"checkIn"`
	DailyTasks struct {
		Tasks []rawTask `json:"tasks"`
	} `json:"dailyTasks"`
	TokenSummary struct {
		Balance        int64 `json:"balance"`
		TotalEarned    int64 `json:"totalEarned"`
		TotalWithdrawn int64 `json:"totalWithdrawn"`
	} `json:"tokenSummary"`
}

// Snapshot 拉取福利中心全量状态。
func (c *Client) Snapshot(ctx context.Context) (*Snapshot, error) {
	res, err := c.call(ctx, http.MethodGet, pathWelfare, nil, nil)
	if err != nil {
		return nil, err
	}
	var raw rawWelfare
	if err := json.Unmarshal(res, &raw); err != nil {
		return nil, &APIError{HTTPStatus: 200, Message: "welfare 结构解析失败: " + err.Error()}
	}
	s := &Snapshot{
		TodayCheckedIn:   raw.CheckIn.TodayCheckedIn,
		ContinuousDays:   raw.CheckIn.CurrentContinuous,
		TotalCheckInDays: raw.CheckIn.TotalCheckInDays,
		LastCheckInDate:  raw.CheckIn.LastCheckInDate,
		Balance:          raw.CheckIn.TokenBalance,
		TotalEarned:      raw.CheckIn.TotalEarned,
		TotalWithdrawn:   raw.CheckIn.TotalWithdrawn,
		TodayReward:      raw.CheckIn.TodayPotential.DailyReward,
		TodayMilestone:   raw.CheckIn.TodayPotential.MilestoneReward,
		NextMilestone: Milestone{
			Days:   raw.CheckIn.NextMilestone.Days,
			Reward: raw.CheckIn.NextMilestone.Reward,
			Remain: raw.CheckIn.NextMilestone.RemainingDay,
		},
	}
	if s.Balance == 0 && raw.TokenSummary.Balance > 0 {
		s.Balance = raw.TokenSummary.Balance
	}
	if s.TotalEarned == 0 {
		s.TotalEarned = raw.TokenSummary.TotalEarned
	}
	if s.TotalWithdrawn == 0 {
		s.TotalWithdrawn = raw.TokenSummary.TotalWithdrawn
	}
	for _, d := range raw.CheckIn.MonthlyCalendar {
		s.Calendar = append(s.Calendar, CalendarDay{Date: d.Date, CheckedIn: d.CheckedIn, Reward: d.Reward})
	}
	for _, t := range raw.DailyTasks.Tasks {
		s.Tasks = append(s.Tasks, Task{
			Key: t.TaskKey, Name: t.TaskName, Type: t.TaskType,
			Threshold: t.Threshold, Progress: t.CurrentProgress,
			Completed: t.Completed, Rewarded: t.Rewarded, RewardTokens: t.RewardTokens,
		})
	}
	return s, nil
}

// CheckIn 执行签到。已签到会返回 ErrAlreadyCheckedIn。
func (c *Client) CheckIn(ctx context.Context) (*CheckInResult, error) {
	res, err := c.call(ctx, http.MethodPost, pathCheckIn, nil, nil)
	if err != nil {
		return nil, err
	}
	var raw struct {
		CheckInDate       string       `json:"checkInDate"`
		DailyReward       int64        `json:"dailyReward"`
		MilestoneReward   int64        `json:"milestoneReward"`
		TotalReward       int64        `json:"totalReward"`
		CurrentContinuous int          `json:"currentContinuousDays"`
		TokenBalance      int64        `json:"tokenBalance"`
		NextMilestone     rawMilestone `json:"nextMilestone"`
	}
	if err := json.Unmarshal(res, &raw); err != nil {
		return nil, &APIError{HTTPStatus: 200, Message: "签到结构解析失败: " + err.Error()}
	}
	return &CheckInResult{
		Date:            raw.CheckInDate,
		DailyReward:     raw.DailyReward,
		MilestoneReward: raw.MilestoneReward,
		TotalReward:     raw.TotalReward,
		ContinuousDays:  raw.CurrentContinuous,
		Balance:         raw.TokenBalance,
		NextMilestone: Milestone{
			Days: raw.NextMilestone.Days, Reward: raw.NextMilestone.Reward, Remain: raw.NextMilestone.RemainingDay,
		},
	}, nil
}

// ClaimTask 领取单个任务奖励。
func (c *Client) ClaimTask(ctx context.Context, taskKey string) error {
	q := url.Values{"taskKey": {taskKey}}
	_, err := c.call(ctx, http.MethodPost, pathTaskClaim, q, nil)
	return err
}

// ReportInteract 上报交互时长（秒）。
//
// 服务端信任该值，因此调用方必须只上报真实发生的墙钟时间——
// Service.runSession 的记账不变式保证了这一点，本方法不接受来自 HTTP 客户端的直接入参。
func (c *Client) ReportInteract(ctx context.Context, seconds int) (*ReportResult, error) {
	if seconds < 0 {
		seconds = 0
	}
	q := url.Values{
		"durationSeconds": {strconv.Itoa(seconds)},
		"clientType":      {"web"},
	}
	res, err := c.call(ctx, http.MethodPost, pathInteract, q, nil)
	if err != nil {
		return nil, err
	}
	// 上游是 camelCase，必须经中间结构转换，否则字段会静默为 0
	// （曾导致配额上限失效：quotaLimit=0 时不再按日上限裁剪）。
	var raw struct {
		TodayTotal int `json:"todayTotal"`
		DailyLimit int `json:"dailyLimit"`
		Accepted   int `json:"accepted"`
	}
	if err := json.Unmarshal(res, &raw); err != nil {
		return nil, &APIError{HTTPStatus: 200, Message: "上报结构解析失败: " + err.Error()}
	}
	return &ReportResult{TodayTotal: raw.TodayTotal, DailyLimit: raw.DailyLimit, Accepted: raw.Accepted}, nil
}

// InviteCode 查询本人邀请码与邀请链接。
func (c *Client) InviteCode(ctx context.Context) (*InviteCode, error) {
	res, err := c.call(ctx, http.MethodGet, pathInviteCode, nil, nil)
	if err != nil {
		return nil, err
	}
	var raw struct {
		InviteCode string `json:"inviteCode"`
		InviteURL  string `json:"inviteUrl"`
	}
	if err := json.Unmarshal(res, &raw); err != nil {
		return nil, &APIError{HTTPStatus: 200, Message: "邀请码结构解析失败: " + err.Error()}
	}
	return &InviteCode{Code: raw.InviteCode, URL: raw.InviteURL}, nil
}

// InviteStatistics 邀请统计。
func (c *Client) InviteStatistics(ctx context.Context) (*InviteStats, error) {
	res, err := c.call(ctx, http.MethodGet, pathInviteStats, nil, nil)
	if err != nil {
		return nil, err
	}
	var raw struct {
		TotalInviteCount          int      `json:"totalInviteCount"`
		MonthInviteCount          int      `json:"monthInviteCount"`
		RechargeCount             int      `json:"rechargeCount"`
		TotalInviteRewardAmount   *float64 `json:"totalInviteRewardAmount"`
		CurrentInviteRewardAmount *float64 `json:"currentInviteRewardAmount"`
	}
	if err := json.Unmarshal(res, &raw); err != nil {
		return nil, &APIError{HTTPStatus: 200, Message: "邀请统计解析失败: " + err.Error()}
	}
	out := &InviteStats{
		TotalCount: raw.TotalInviteCount, MonthCount: raw.MonthInviteCount, RechargeCount: raw.RechargeCount,
	}
	if raw.TotalInviteRewardAmount != nil {
		out.TotalReward = *raw.TotalInviteRewardAmount
	}
	if raw.CurrentInviteRewardAmount != nil {
		out.CurrentReward = *raw.CurrentInviteRewardAmount
	}
	return out, nil
}

// InviteUsers 受邀用户列表。
func (c *Client) InviteUsers(ctx context.Context, pageNum, pageSize int) (*InviteList, error) {
	if pageNum <= 0 {
		pageNum = 1
	}
	if pageSize <= 0 || pageSize > 100 {
		pageSize = 20
	}
	q := url.Values{"pageNum": {strconv.Itoa(pageNum)}, "pageSize": {strconv.Itoa(pageSize)}}
	res, err := c.call(ctx, http.MethodGet, pathInviteList, q, nil)
	if err != nil {
		return nil, err
	}
	var raw struct {
		Total int              `json:"total"`
		List  []map[string]any `json:"list"`
	}
	if err := json.Unmarshal(res, &raw); err != nil {
		return nil, &APIError{HTTPStatus: 200, Message: "邀请列表解析失败: " + err.Error()}
	}
	if raw.List == nil {
		raw.List = []map[string]any{}
	}
	return &InviteList{Total: raw.Total, List: raw.List}, nil
}

// BindStatus 查询本账号是否已绑定邀请码。
func (c *Client) BindStatus(ctx context.Context) (*BindStatus, error) {
	res, err := c.call(ctx, http.MethodGet, pathBindJudge, nil, nil)
	if err != nil {
		return nil, err
	}
	var raw struct {
		IsBind         bool   `json:"isBind"`
		BindInviteCode string `json:"bindInviteCode"`
		RewardInfo     any    `json:"rewardInfo"`
		RewardRate     any    `json:"rewardRate"`
	}
	if err := json.Unmarshal(res, &raw); err != nil {
		return nil, &APIError{HTTPStatus: 200, Message: "绑码状态解析失败: " + err.Error()}
	}
	b := &BindStatus{Bound: raw.IsBind, Code: raw.BindInviteCode}
	if raw.RewardInfo != nil || raw.RewardRate != nil {
		b.Judge = map[string]any{"reward_info": raw.RewardInfo, "reward_rate": raw.RewardRate}
	}
	return b, nil
}

// BindInviteCode 绑定邀请码。这是不可逆的账号级动作，仅由管理面显式调用。
func (c *Client) BindInviteCode(ctx context.Context, code string) error {
	q := url.Values{"inviteCode": {code}}
	_, err := c.call(ctx, http.MethodGet, pathBindCode, q, nil)
	return err
}

// Transactions 福利 token 流水。
func (c *Client) Transactions(ctx context.Context, page, size int) ([]map[string]any, error) {
	if page <= 0 {
		page = 0
	}
	if size <= 0 || size > 100 {
		size = 20
	}
	q := url.Values{"page": {strconv.Itoa(page)}, "size": {strconv.Itoa(size)}}
	res, err := c.call(ctx, http.MethodGet, pathTransactions, q, nil)
	if err != nil {
		return nil, err
	}
	var raw struct {
		Content []map[string]any `json:"content"`
	}
	if err := json.Unmarshal(res, &raw); err != nil {
		return nil, &APIError{HTTPStatus: 200, Message: "流水解析失败: " + err.Error()}
	}
	if raw.Content == nil {
		raw.Content = []map[string]any{}
	}
	return raw.Content, nil
}

// IsAlreadyCheckedIn 判断错误是否为「今日已签到」（上游 422 BUSINESS_FAIL）。
// 这是幂等路径上的正常结果，不应上报为失败。
func IsAlreadyCheckedIn(err error) bool {
	var e *APIError
	if !errors.As(err, &e) {
		return false
	}
	return e.HTTPStatus == http.StatusUnprocessableEntity &&
		(strings.Contains(e.Message, "已签到") || strings.Contains(e.Message, "already"))
}

// IsAlreadyClaimed 判断错误是否为「已领取」。
func IsAlreadyClaimed(err error) bool {
	var e *APIError
	if !errors.As(err, &e) {
		return false
	}
	return strings.Contains(e.Message, "已领取") || strings.Contains(e.Message, "already")
}

// IsNotComplete 判断错误是否为「任务未完成」。
func IsNotComplete(err error) bool {
	var e *APIError
	if !errors.As(err, &e) {
		return false
	}
	return strings.Contains(e.Message, "未完成") || strings.Contains(e.Message, "not complete")
}
