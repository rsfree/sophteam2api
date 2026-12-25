// Package reqlog 记录请求级明细，用于回答「这次调用用了哪个号、为什么失败」。
//
// 池的台账只有聚合数字（requests / errors / tokens），排障时无法定位单次请求。
// 这里保留最近 N 条明细（内存环形缓冲），不落盘——明细含模型名与错误文本，
// 落盘会放大隐私面，且排查只需要最近窗口。
package reqlog

import (
	"sort"
	"sync"
	"time"
)

// 三种调用方式（本质是三个池）：
//
//	ChannelV1   /v1/*      —— 号池：stkp- / 3ae_ / 服务密钥
//	ChannelCode /code、/code/v1/* —— Code 池：设备授权 + 租约 → SAT（SOPHTEAM_CODE 额度）
//	ChannelSAT  /sat/v1/*  —— SAT 直连（实验通道，默认关闭）
const (
	ChannelV1   = "v1"
	ChannelCode = "code"
	// ChannelAgent /agent/v1/* —— SophTeam Agent（Web 会话 → 团队域 Agent，信控额度）。
	ChannelAgent = "agent"
	ChannelSAT   = "sat"
)

// Entry 单次上游调用的明细。
type Entry struct {
	At           time.Time `json:"at"`
	Channel      string    `json:"channel"`
	AccountID    string    `json:"account_id"`
	AccountLabel string    `json:"account_label,omitempty"`
	Model        string    `json:"model"`
	Path         string    `json:"path"`
	Status       int       `json:"status"`
	LatencyMS    int64     `json:"latency_ms"`
	PromptTokens int       `json:"prompt_tokens"`
	OutputTokens int       `json:"output_tokens"`
	// CachedTokens 是上游 prompt cache 命中的输入 token（prompt_tokens 的子集，
	// Code 通道取引擎 cache_read_input_tokens，/v1 通道取 prompt_tokens_details.cached_tokens）。
	CachedTokens int  `json:"cached_tokens,omitempty"`
	Stream       bool `json:"stream"`
	// CacheHit 是网关本地响应缓存命中（非上游 prompt cache）。
	CacheHit bool `json:"cache_hit,omitempty"`
	// Credits Code 通道的引擎计费（/v1 号池为 0）。
	Credits float64 `json:"credits,omitempty"`
	Error   string  `json:"error,omitempty"`
	// Attempts 换号次数：>1 说明首次选号失败后重试过。
	Attempts int `json:"attempts,omitempty"`
}

// Filter 查询过滤条件，空值表示不限。
type Filter struct {
	Channel   string
	Model     string
	AccountID string
	OnlyError bool
}

// ChannelOf 归一化通道名：旧记录没有该字段时按 v1 处理。
func ChannelOf(e Entry) string {
	if e.Channel == "" {
		return ChannelV1
	}
	return e.Channel
}

// Stats 聚合统计。
type Stats struct {
	Total        int64            `json:"total"`
	OK           int64            `json:"ok"`
	Failed       int64            `json:"failed"`
	CacheHits    int64            `json:"cache_hits"`
	Tokens       int64            `json:"tokens"`
	PromptTokens int64            `json:"prompt_tokens"`
	CachedTokens int64            `json:"cached_tokens"`
	Credits      float64          `json:"credits"`
	AvgLatencyMS int64            `json:"avg_latency_ms"`
	ByModel      map[string]int64 `json:"by_model"`
	ByAccount    map[string]int64 `json:"by_account"`
	ByStatus     map[int]int64    `json:"by_status"`
	ByChannel    map[string]int64 `json:"by_channel"`
	// ModelTokens 按模型累计 token，用于判断额度花在哪。
	ModelTokens map[string]int64 `json:"model_tokens"`
}

// Log 环形缓冲。并发安全。
type Log struct {
	mu      sync.Mutex
	entries []Entry
	head    int
	filled  bool
	max     int

	// 累计计数不随环形覆盖丢失，聚合查询要能回答「总共多少」而不只是「最近多少」。
	total        int64
	ok           int64
	failed       int64
	cacheHit     int64
	tokens       int64
	promptTokens int64
	cachedTokens int64
	credits      float64
	latency      int64
	byModel      map[string]int64
	byAcct       map[string]int64
	byStatus     map[int]int64
	byChan       map[string]int64
	mdlTok       map[string]int64
}

// New 构造缓冲。max <= 0 时取默认 2000 条。
func New(max int) *Log {
	if max <= 0 {
		max = 2000
	}
	return &Log{
		entries:  make([]Entry, max),
		max:      max,
		byModel:  map[string]int64{},
		byAcct:   map[string]int64{},
		byStatus: map[int]int64{},
		byChan:   map[string]int64{},
		mdlTok:   map[string]int64{},
	}
}

// Add 记录一条明细。
func (l *Log) Add(e Entry) {
	if e.At.IsZero() {
		e.At = time.Now()
	}
	e.Channel = ChannelOf(e)
	l.mu.Lock()
	defer l.mu.Unlock()

	l.entries[l.head] = e
	l.head = (l.head + 1) % l.max
	if l.head == 0 {
		l.filled = true
	}

	l.total++
	l.latency += e.LatencyMS
	tok := int64(e.PromptTokens + e.OutputTokens)
	l.tokens += tok
	l.promptTokens += int64(e.PromptTokens)
	l.cachedTokens += int64(e.CachedTokens)
	l.credits += e.Credits
	if e.CacheHit {
		l.cacheHit++
	}
	if e.Status >= 200 && e.Status < 400 {
		l.ok++
	} else {
		l.failed++
	}
	if e.Model != "" {
		l.byModel[e.Model]++
		l.mdlTok[e.Model] += tok
	}
	if e.AccountID != "" {
		l.byAcct[e.AccountID]++
	}
	l.byChan[e.Channel]++
	l.byStatus[e.Status]++
}

// Recent 按时间倒序返回最近明细。limit <= 0 时返回全部保留项。
func (l *Log) Recent(limit int, f Filter) []Entry {
	l.mu.Lock()
	defer l.mu.Unlock()

	n := l.head
	if l.filled {
		n = l.max
	}
	out := make([]Entry, 0, n)
	// 从最新往回扫，天然是时间倒序
	for i := 0; i < n; i++ {
		idx := (l.head - 1 - i + l.max*2) % l.max
		e := l.entries[idx]
		if e.At.IsZero() {
			continue
		}
		if f.Channel != "" && ChannelOf(e) != f.Channel {
			continue
		}
		if f.Model != "" && e.Model != f.Model {
			continue
		}
		if f.AccountID != "" && e.AccountID != f.AccountID {
			continue
		}
		if f.OnlyError && e.Status >= 200 && e.Status < 400 {
			continue
		}
		out = append(out, e)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

// Stats 返回累计聚合。
func (l *Log) Stats() Stats {
	l.mu.Lock()
	defer l.mu.Unlock()

	s := Stats{
		Total:        l.total,
		OK:           l.ok,
		Failed:       l.failed,
		CacheHits:    l.cacheHit,
		Tokens:       l.tokens,
		PromptTokens: l.promptTokens,
		CachedTokens: l.cachedTokens,
		Credits:      l.credits,
		ByModel:      map[string]int64{},
		ByAccount:    map[string]int64{},
		ByStatus:     map[int]int64{},
		ByChannel:    map[string]int64{},
		ModelTokens:  map[string]int64{},
	}
	if l.total > 0 {
		s.AvgLatencyMS = l.latency / l.total
	}
	for k, v := range l.byModel {
		s.ByModel[k] = v
	}
	for k, v := range l.byAcct {
		s.ByAccount[k] = v
	}
	for k, v := range l.byStatus {
		s.ByStatus[k] = v
	}
	for k, v := range l.byChan {
		s.ByChannel[k] = v
	}
	for k, v := range l.mdlTok {
		s.ModelTokens[k] = v
	}
	return s
}

// TopModels 按调用量倒序返回模型名，便于面板直接展示。
func (s Stats) TopModels(n int) []string {
	keys := make([]string, 0, len(s.ByModel))
	for k := range s.ByModel {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if s.ByModel[keys[i]] != s.ByModel[keys[j]] {
			return s.ByModel[keys[i]] > s.ByModel[keys[j]]
		}
		return keys[i] < keys[j]
	})
	if n > 0 && len(keys) > n {
		keys = keys[:n]
	}
	return keys
}
