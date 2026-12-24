// Package errstats 聚合 Code 池尝试级错误分布（面板「Code 池 · 错误分布」的数据源）。
//
// 解决的问题：请求日志只有最终状态码与一条 error 文本，看不到「为什么失败」；
// 容器日志是一行行流水，无法一眼看出哪个错误在放大、影响哪些模型。这里把每次
// 失败尝试按 (来源, 错误分类, 状态/错误码, 模型, 典型信息) 聚合成一张有序表，
// 并按小时分桶保留最近 24 小时（面板可切窗口）。
//
// 与 workbuddy2api 错误分布同一套双形态设计：
//   - entries（上游原始错误，尝试级）：引擎 error / refused 终态、引擎进程退出、
//     超时、Code 池取号失败——每次失败尝试一条，含换号 / 重试后恢复成功的尝试；
//   - client_entries（客户端可见错误，最终态）：客户端实际收到的错误响应——
//     每次失败请求一条（HTTP 错误体由响应观察器在出口解析；SSE 流内错误帧由
//     流式路径显式记录），并附产生该错误的上游原始形态。
//
// 纯进程内内存（与 reqlog 同哲学）：重启清零、不落盘；只收错误码与错误文案，
// 不记录请求正文、账号标识或密钥。
package errstats

import (
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// MaxWindowHours 小时分桶的保留窗口（面板最大查询窗口）。
	MaxWindowHours = 24
	// maxEntries 聚合键上限：超出后归入溢出桶（防畸形流量把内存打爆）。
	maxEntries = 256
	// maxMessageLen 典型信息的展示长度上限（rune 数）。
	maxMessageLen = 300
)

// 错误来源（Event.Source）。
const (
	SourceUpstream  = "upstream"  // 引擎错误终态（result is_error / refused，含上游拒绝与内容拦截）
	SourceStream    = "stream"    // 流式失败（事件流关闭但缺失终态）
	SourceTransport = "transport" // 引擎进程退出 / 超时 / 传输层失败
	SourceLocal     = "local"     // 本地调度失败（Code 池取号失败 / 引擎不可用 / 会话失效）
)

// 客户端可见错误的形态（ClientEvent.Form）。
const (
	FormHTTP          = "http"            // HTTP 4xx/5xx 错误响应体（JSON）
	FormSSEErrorFrame = "sse_error_frame" // HTTP 200 SSE 流内的 error 帧
)

// volatileIDRe 匹配错误文案里的易变标识（16 位以上十六进制串、req- 前缀 ID）。
// 同一错误每次请求的随机 ID 不同；一旦它出现在聚合键的 message 字段里，
// 同一种错误会被拆成 N 行 count=1。归一化正文后仍兜一道底：任何来源的易变
// ID 都不参与分组。
var volatileIDRe = regexp.MustCompile(`(?:req-[0-9a-fA-F]{6,}|[0-9a-fA-F]{16,})`)

// tempDirRe 匹配引擎临时目录名（sophteam-code-xxxx / sophteam-catalog-xxxx）：
// 引擎 stderr 常带这个路径，随机后缀不同会把同一错误拆成多行。
var tempDirRe = regexp.MustCompile(`sophteam-(?:code|catalog)-[A-Za-z0-9]+`)

// Event 一次尝试级失败的原始输入（由 Code 通道失败分支调用）。
type Event struct {
	Time    time.Time
	Source  string // upstream | stream | transport | local；空 = upstream
	Kind    string // 错误分类（rejected / refused / engine_error / engine_exit / timeout / stream_interrupted / pool / …）
	Status  int    // 观测到的 HTTP 状态（无 HTTP 语义时为 0）
	BizCode int    // 引擎 error_code / 上游业务码（无则 0）
	Model   string // 请求模型显示名（可空）
	Message string // 上游错误原文 / 诊断信息
}

// Entry 聚合后的一行尝试级错误。
type Entry struct {
	Source    string    `json:"source"`
	Kind      string    `json:"kind,omitempty"`
	Status    int       `json:"status,omitempty"`
	BizCode   int       `json:"biz_code,omitempty"`
	Model     string    `json:"model,omitempty"`
	Message   string    `json:"message"`
	Count     int64     `json:"count"`
	FirstSeen time.Time `json:"first_seen"`
	LastSeen  time.Time `json:"last_seen"`
	// Hourly 对齐到当前小时的最近 WindowHours 个小时桶（[0] 最早，[len-1] 当前小时）。
	Hourly []int64 `json:"hourly"`
}

// UpstreamRaw 客户端错误的「上游原始错误」一列（上游侧形态）。
type UpstreamRaw struct {
	Source  string `json:"source,omitempty"`
	Kind    string `json:"kind,omitempty"`
	Status  int    `json:"status,omitempty"`
	BizCode int    `json:"biz_code,omitempty"`
	Message string `json:"message"`
}

// ClientEvent 一条最终返回给客户端的错误响应（请求级，一次失败请求一条）。
//
// 与 Event（尝试级原始错误）是同一错误链路的两种展示形态：Event 记的是
// 「上游/引擎/池对网关回了什么」，ClientEvent 记的是「网关最终回给客户端什么」
// （HTTP 错误体，或 SSE 流内错误帧）。换号 / 重试后恢复成功的尝试只有 Event
// 没有 ClientEvent；前置校验失败（参数 / 模型 / 限价）则只有 ClientEvent。
type ClientEvent struct {
	Time    time.Time
	Status  int    // 客户端实际收到的 HTTP 状态（SSE 流内错误帧为 200）
	Form    string // http | sse_error_frame；空 = http
	Type    string // 归一化后的 error.type
	Code    string // 归一化后的 error.code
	Param   string // 归一化后的 error.param（空 = null）
	Model   string // 请求模型（可空）
	Message string // 归一化后的 error.message（固定安全文案）
	Hint    string // 网关内部诊断（可选）
	// Upstream 产生这条客户端错误的上游原始错误；nil = 未调用上游（本地前置错误）。
	Upstream *UpstreamRaw
}

// ClientEntry 聚合后的一行「客户端可见错误」（含同一错误的上游原始形态）。
type ClientEntry struct {
	Status    int          `json:"status"`
	Form      string       `json:"form,omitempty"`
	Type      string       `json:"type,omitempty"`
	Code      string       `json:"code,omitempty"`
	Param     string       `json:"param,omitempty"`
	Model     string       `json:"model,omitempty"`
	Message   string       `json:"message"`
	Hint      string       `json:"hint,omitempty"`
	Upstream  *UpstreamRaw `json:"upstream,omitempty"`
	Count     int64        `json:"count"`
	FirstSeen time.Time    `json:"first_seen"`
	LastSeen  time.Time    `json:"last_seen"`
	// Hourly 对齐到当前小时的最近 WindowHours 个小时桶（[0] 最早，[len-1] 当前小时）。
	Hourly []int64 `json:"hourly"`
}

// Snapshot 面板一次查询的完整结果。
type Snapshot struct {
	GeneratedAt time.Time `json:"generated_at"`
	WindowHours int       `json:"window_hours"`
	// Total / Entries 上游原始错误（尝试级：每次失败尝试一条，含换号后恢复的尝试）。
	Total   int64   `json:"total"`
	Entries []Entry `json:"entries"`
	// ClientTotal / ClientEntries 客户端可见错误（最终态：一次失败请求一条）。
	ClientTotal   int64         `json:"client_total"`
	ClientEntries []ClientEntry `json:"client_entries"`
}

type bucket struct {
	source string
	kind   string
	status int
	biz    int
	model  string
	msg    string
	count  int64
	first  time.Time
	last   time.Time
	hourly map[int64]int64 // hourStart(unix) -> count
}

type clientBucket struct {
	status int
	form   string
	typ    string
	code   string
	param  string
	model  string
	msg    string
	hint   string
	up     UpstreamRaw // 上游原始错误（零值 = 未调用上游）
	hasUp  bool
	count  int64
	first  time.Time
	last   time.Time
	hourly map[int64]int64 // hourStart(unix) -> count
}

// Recorder 并发安全的错误分布聚合器。nil 安全（所有方法可对 nil 调用）。
type Recorder struct {
	mu      sync.Mutex
	entries map[string]*bucket
	clients map[string]*clientBucket
	now     func() time.Time // 测试注入时钟；nil 用 time.Now
}

// New 创建聚合器。
func New() *Recorder {
	return &Recorder{entries: map[string]*bucket{}, clients: map[string]*clientBucket{}}
}

func (r *Recorder) clock() time.Time {
	if r != nil && r.now != nil {
		return r.now()
	}
	return time.Now()
}

// Record 记录一次尝试级失败。
func (r *Recorder) Record(e Event) {
	if r == nil {
		return
	}
	now := r.clock()
	if e.Time.IsZero() {
		e.Time = now
	}
	src := e.Source
	if src == "" {
		src = SourceUpstream
	}
	msg := NormalizeMessage(e.Message)
	key := src + "\x1f" + e.Kind + "\x1f" + strconv.Itoa(e.Status) + "\x1f" +
		strconv.Itoa(e.BizCode) + "\x1f" + e.Model + "\x1f" + msg
	hour := e.Time.Truncate(time.Hour).Unix()

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.entries == nil {
		r.entries = map[string]*bucket{}
	}
	b := r.entries[key]
	if b == nil && len(r.entries) >= maxEntries {
		// 溢出桶：聚合上限外的所有错误折叠成一行，面板仍能看见「还有其它」。
		const ok = "\x00overflow"
		key = ok
		b = r.entries[key]
		if b == nil {
			b = &bucket{source: "other", msg: "其他错误（超出聚合上限）", hourly: map[int64]int64{}}
			r.entries[key] = b
		}
	}
	if b == nil {
		b = &bucket{
			source: src, kind: e.Kind, status: e.Status,
			biz: e.BizCode, model: e.Model, msg: msg,
			hourly: map[int64]int64{},
		}
		r.entries[key] = b
	}
	b.count++
	if b.first.IsZero() || e.Time.Before(b.first) {
		b.first = e.Time
	}
	if b.last.IsZero() || e.Time.After(b.last) {
		b.last = e.Time
	}
	b.hourly[hour]++
	trimHourlyWindow(b.hourly, hour)
}

// RecordClient 记录一条最终返回给客户端的错误响应（请求级最终态：HTTP 错误体 /
// SSE 流内错误帧）。与 Record 的尝试级原始错误分表聚合。
func (r *Recorder) RecordClient(e ClientEvent) {
	if r == nil {
		return
	}
	now := r.clock()
	if e.Time.IsZero() {
		e.Time = now
	}
	form := e.Form
	if form == "" {
		form = FormHTTP
	}
	msg := NormalizeMessage(e.Message)
	hint := NormalizeMessage(e.Hint)
	var up UpstreamRaw
	hasUp := false
	if e.Upstream != nil && (strings.TrimSpace(e.Upstream.Message) != "" || e.Upstream.Source != "" || e.Upstream.Kind != "" ||
		e.Upstream.Status != 0 || e.Upstream.BizCode != 0) {
		hasUp = true
		up = UpstreamRaw{
			Source: e.Upstream.Source, Kind: e.Upstream.Kind, Status: e.Upstream.Status,
			BizCode: e.Upstream.BizCode, Message: NormalizeMessage(e.Upstream.Message),
		}
	}
	// hint（内部诊断）不参与聚合键：它可能随时间变化，入键会把同一错误拆成多行；
	// 桶内保留首次非空值用于展示。
	key := strconv.Itoa(e.Status) + "\x1f" + form + "\x1f" + e.Type + "\x1f" + e.Code + "\x1f" + e.Param +
		"\x1f" + e.Model + "\x1f" + msg +
		"\x1f" + strconv.FormatBool(hasUp) + "\x1f" + up.Source + "\x1f" + up.Kind + "\x1f" +
		strconv.Itoa(up.Status) + "\x1f" + strconv.Itoa(up.BizCode) + "\x1f" + up.Message
	hour := e.Time.Truncate(time.Hour).Unix()

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.clients == nil {
		r.clients = map[string]*clientBucket{}
	}
	b := r.clients[key]
	if b == nil && len(r.clients) >= maxEntries {
		const ok = "\x00client-overflow"
		key = ok
		b = r.clients[key]
		if b == nil {
			b = &clientBucket{form: form, msg: "其他错误（超出聚合上限）", hourly: map[int64]int64{}}
			r.clients[key] = b
		}
	}
	if b == nil {
		b = &clientBucket{
			status: e.Status, form: form, typ: e.Type, code: e.Code, param: e.Param, model: e.Model,
			msg: msg, hint: hint, up: up, hasUp: hasUp, hourly: map[int64]int64{},
		}
		r.clients[key] = b
	}
	if b.hint == "" && hint != "" {
		b.hint = hint
	}
	b.count++
	if b.first.IsZero() || e.Time.Before(b.first) {
		b.first = e.Time
	}
	if b.last.IsZero() || e.Time.After(b.last) {
		b.last = e.Time
	}
	b.hourly[hour]++
	trimHourlyWindow(b.hourly, hour)
}

// trimHourlyWindow 清理超出保留窗口的小时桶（保留 MaxWindowHours+1 个小时，避免
// 边界抖动丢数据）。
func trimHourlyWindow(hourly map[int64]int64, hour int64) {
	if len(hourly) <= MaxWindowHours+1 {
		return
	}
	cutoff := hour - int64(MaxWindowHours)*3600
	for h := range hourly {
		if h < cutoff {
			delete(hourly, h)
		}
	}
}

// Snapshot 返回最近 hours 小时的错误分布（按次数降序；hours 缺省/越界按 24 处理）。
func (r *Recorder) Snapshot(hours int) Snapshot {
	if hours <= 0 {
		hours = MaxWindowHours
	}
	if hours > MaxWindowHours {
		hours = MaxWindowHours
	}
	now := r.clock()
	curHour := now.Truncate(time.Hour)
	out := Snapshot{GeneratedAt: now, WindowHours: hours, Entries: []Entry{}, ClientEntries: []ClientEntry{}}
	if r == nil {
		return out
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, b := range r.entries {
		hourly := make([]int64, hours)
		var sum int64
		for i := 0; i < hours; i++ {
			h := curHour.Add(-time.Duration(hours-1-i) * time.Hour).Unix()
			v := b.hourly[h]
			hourly[i] = v
			sum += v
		}
		if sum == 0 {
			continue
		}
		out.Total += sum
		out.Entries = append(out.Entries, Entry{
			Source:    b.source,
			Kind:      b.kind,
			Status:    b.status,
			BizCode:   b.biz,
			Model:     b.model,
			Message:   b.msg,
			Count:     sum,
			FirstSeen: b.first,
			LastSeen:  b.last,
			Hourly:    hourly,
		})
	}
	sort.Slice(out.Entries, func(i, j int) bool {
		a, b := out.Entries[i], out.Entries[j]
		if a.Count != b.Count {
			return a.Count > b.Count
		}
		if a.Source != b.Source {
			return a.Source < b.Source
		}
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		if a.Status != b.Status {
			return a.Status < b.Status
		}
		if a.BizCode != b.BizCode {
			return a.BizCode < b.BizCode
		}
		if a.Model != b.Model {
			return a.Model < b.Model
		}
		return a.Message < b.Message
	})
	for _, b := range r.clients {
		hourly := make([]int64, hours)
		var sum int64
		for i := 0; i < hours; i++ {
			h := curHour.Add(-time.Duration(hours-1-i) * time.Hour).Unix()
			v := b.hourly[h]
			hourly[i] = v
			sum += v
		}
		if sum == 0 {
			continue
		}
		out.ClientTotal += sum
		ce := ClientEntry{
			Status:    b.status,
			Form:      b.form,
			Type:      b.typ,
			Code:      b.code,
			Param:     b.param,
			Model:     b.model,
			Message:   b.msg,
			Hint:      b.hint,
			Count:     sum,
			FirstSeen: b.first,
			LastSeen:  b.last,
			Hourly:    hourly,
		}
		if b.hasUp {
			up := b.up
			ce.Upstream = &up
		}
		out.ClientEntries = append(out.ClientEntries, ce)
	}
	sort.Slice(out.ClientEntries, func(i, j int) bool {
		a, b := out.ClientEntries[i], out.ClientEntries[j]
		if a.Count != b.Count {
			return a.Count > b.Count
		}
		if a.Status != b.Status {
			return a.Status < b.Status
		}
		if a.Form != b.Form {
			return a.Form < b.Form
		}
		if a.Code != b.Code {
			return a.Code < b.Code
		}
		if a.Model != b.Model {
			return a.Model < b.Model
		}
		if a.Message != b.Message {
			return a.Message < b.Message
		}
		if a.Hint != b.Hint {
			return a.Hint < b.Hint
		}
		return upstreamSortKey(a.Upstream) < upstreamSortKey(b.Upstream)
	})
	return out
}

// upstreamSortKey 客户端错误排序的末级 tie-break（上游原始错误形态）。
func upstreamSortKey(u *UpstreamRaw) string {
	if u == nil {
		return ""
	}
	return u.Source + "\x1f" + u.Kind + "\x1f" + strconv.Itoa(u.Status) + "\x1f" +
		strconv.Itoa(u.BizCode) + "\x1f" + u.Message
}

// NormalizeMessage 压平空白、抹平易变 ID 与引擎临时目录名并截断到展示上限。
func NormalizeMessage(s string) string {
	out := strings.Join(strings.Fields(s), " ")
	out = volatileIDRe.ReplaceAllString(out, "<id>")
	out = tempDirRe.ReplaceAllString(out, "sophteam-tmp")
	r := []rune(out)
	if len(r) > maxMessageLen {
		return string(r[:maxMessageLen]) + "…"
	}
	return out
}
