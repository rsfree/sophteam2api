package welfare

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
)

// 上游业务路径（均在 /api 前缀下）。恢复范围：签到 / 领奖 / 提现。
const (
	pathWelfare   = "/api/sys/checkin/welfare"
	pathCheckIn   = "/api/sys/checkin/do"
	pathTaskClaim = "/api/sys/checkin/task/claim"
	pathWithdraw  = "/api/sys/checkin/token/withdraw"
)

// Task 每日任务（只读展示 + 达标领取）。threshold / progress 单位为秒（INTERACT）或分（RECHARGE）。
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

// WithdrawResult 提现结果（全部提现）。TokensPerCny 由服务端回传（实测 500000）。
type WithdrawResult struct {
	TokensWithdrawn   int64   `json:"tokens_withdrawn"`
	CnyAmount         float64 `json:"cny_amount"`
	TokenBalanceAfter int64   `json:"token_balance_after"`
	CnyBalanceAfter   float64 `json:"cny_balance_after"`
	TokensPerCny      int64   `json:"tokens_per_cny"`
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
	res, err := c.call(ctx, http.MethodGet, pathWelfare, nil)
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
	res, err := c.call(ctx, http.MethodPost, pathCheckIn, nil)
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
	_, err := c.call(ctx, http.MethodPost, pathTaskClaim+"?"+q.Encode(), nil)
	return err
}

// Withdraw 把全部福利 token 提现到组织余额（POST body {}，空参数即全部提现）。
//
// 不可逆：上游没有反向接口，totalWithdrawn 只增不减。只在确认余额 > 0 时调用
// （Service.WithdrawIfAny 先读快照再决定）。
func (c *Client) Withdraw(ctx context.Context) (*WithdrawResult, error) {
	res, err := c.call(ctx, http.MethodPost, pathWithdraw, map[string]any{})
	if err != nil {
		return nil, err
	}
	var raw struct {
		TokensWithdrawn   int64   `json:"tokensWithdrawn"`
		CnyAmount         float64 `json:"cnyAmount"`
		TokenBalanceAfter int64   `json:"tokenBalanceAfter"`
		CnyBalanceAfter   float64 `json:"cnyBalanceAfter"`
		TokensPerCny      int64   `json:"tokensPerCny"`
	}
	if err := json.Unmarshal(res, &raw); err != nil {
		return nil, &APIError{HTTPStatus: 200, Message: "提现结构解析失败: " + err.Error()}
	}
	return &WithdrawResult{
		TokensWithdrawn:   raw.TokensWithdrawn,
		CnyAmount:         raw.CnyAmount,
		TokenBalanceAfter: raw.TokenBalanceAfter,
		CnyBalanceAfter:   raw.CnyBalanceAfter,
		TokensPerCny:      raw.TokensPerCny,
	}, nil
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
