package api

// Code 通道错误分布（errstats）接入。
//
// 两种记录形态（与 workbuddy2api 错误分布同构）：
//   - 尝试级（上游原始错误）：引擎 error / refused 终态（parseEngine 抽出的
//     error_code + errors[]）、事件流缺失终态、引擎进程退出 / 超时、Code 池取号
//     失败——每次失败尝试一条，含静默重试 / 换号后恢复成功的尝试；
//   - 请求级（客户端可见错误）：网关最终返回给客户端的错误响应——HTTP 错误体由
//     statusWriter 在出口捕获并解析固定四键（message / type / param / code），
//     SSE 流内错误帧由 chatStream 显式记录；同时附上最近一次失败尝试的上游原始
//     形态（codeErrTrace 槽，随请求 context 传递）。
//
// 所有方法 nil 安全：Server.ErrStats == nil 时全部跳过（既有测试与未接线实例）。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rsfree/sophteam2api/internal/code"
	"github.com/rsfree/sophteam2api/internal/codepool"
	"github.com/rsfree/sophteam2api/internal/errstats"
	"github.com/rsfree/sophteam2api/internal/reqlog"
)

// codeErrTrace 单次 HTTP 请求的错误追踪：最近一次失败尝试的上游原始形态。
type codeErrTrace struct {
	mu sync.Mutex
	up *errstats.UpstreamRaw
}

func (t *codeErrTrace) setUpstream(u errstats.UpstreamRaw) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.up = &u
	t.mu.Unlock()
}

func (t *codeErrTrace) upstream() *errstats.UpstreamRaw {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.up == nil {
		return nil
	}
	cp := *t.up
	return &cp
}

func (t *codeErrTrace) hasUpstream() bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.up != nil
}

type codeErrTraceKey struct{}

// withCodeErrTrace 给请求挂一个错误追踪槽（值随 r.WithContext 传给下游函数）。
func withCodeErrTrace(r *http.Request) (*http.Request, *codeErrTrace) {
	tr := &codeErrTrace{}
	return r.WithContext(context.WithValue(r.Context(), codeErrTraceKey{}, tr)), tr
}

func codeErrTraceOf(r *http.Request) *codeErrTrace {
	if r == nil {
		return nil
	}
	tr, _ := r.Context().Value(codeErrTraceKey{}).(*codeErrTrace)
	return tr
}

// noteCodeAttempt 记录一次尝试级失败，并把它的上游原始形态写入请求追踪槽
// （随后写出的客户端可见错误会带上这一列）。
func (s *Server) noteCodeAttempt(r *http.Request, model string, e errstats.Event) {
	if s == nil || s.ErrStats == nil {
		return
	}
	if e.Time.IsZero() {
		e.Time = time.Now()
	}
	if e.Model == "" {
		e.Model = model
	}
	if e.Source == "" {
		e.Source = errstats.SourceUpstream
	}
	s.ErrStats.Record(e)
	if tr := codeErrTraceOf(r); tr != nil {
		tr.setUpstream(errstats.UpstreamRaw{
			Source: e.Source, Kind: e.Kind, Status: e.Status, BizCode: e.BizCode,
			Message: errstats.NormalizeMessage(e.Message),
		})
	}
}

// engineEventToErrEvent 把引擎错误终态（parseEngine 的 error / refused 事件）转成
// 错误分布的尝试级输入：kind 区分上游拒绝参数（rejected）、内容拦截（refused）
// 与其它错误终态（engine_error），BizCode 记引擎 error_code。
func engineEventToErrEvent(ev engineEventCompact, model string) errstats.Event {
	kind := "engine_error"
	switch {
	case ev.Kind == "refused":
		kind = "refused"
	case ev.Rejected:
		kind = "rejected"
	}
	msg := strings.TrimSpace(strings.Join(ev.Errors, "; "))
	if msg == "" {
		switch {
		case kind == "refused":
			msg = "上游内容拦截（error_code 406）"
		case ev.ErrorCode != 0:
			msg = fmt.Sprintf("引擎错误终态（error_code %d）", ev.ErrorCode)
		default:
			msg = "引擎错误终态"
		}
	}
	return errstats.Event{Source: errstats.SourceUpstream, Kind: kind, BizCode: ev.ErrorCode, Model: model, Message: msg}
}

// noiseErrEvent 是模型整段输出泄漏成工具调用载荷（noise）的尝试级记录。
func noiseErrEvent(model string) errstats.Event {
	return errstats.Event{
		Source: errstats.SourceUpstream, Kind: "noise", Model: model,
		Message: "上游正文为工具调用泄漏（noise），无可用内容",
	}
}

// classifyCodeErr 把引擎 / 池 / 工具会话错误归类成错误分布的 (source, kind, message)。
// 返回空 source 表示不记录（客户端主动断开）。
func classifyCodeErr(err error) (source, kind, msg string) {
	if err == nil {
		return "", "", ""
	}
	text := err.Error()
	lower := strings.ToLower(text)
	switch {
	case errors.Is(err, errNoise):
		return errstats.SourceUpstream, "noise", "上游正文为工具调用泄漏（noise），无可用内容"
	case errors.Is(err, errRefused):
		return errstats.SourceUpstream, "refused", "上游内容拦截"
	case errors.Is(err, errEngine):
		return errstats.SourceUpstream, "engine_error", "引擎返回错误终态"
	case errors.Is(err, errInterrupted):
		return errstats.SourceStream, "stream_interrupted", "事件流关闭但未收到 result 终态"
	case errors.Is(err, context.DeadlineExceeded), strings.Contains(text, "超时"),
		strings.Contains(lower, "timeout"), strings.Contains(lower, "deadline exceeded"):
		return errstats.SourceTransport, "timeout", text
	case strings.Contains(text, "引擎退出"):
		return errstats.SourceTransport, "engine_exit", text
	case strings.Contains(text, "引擎不可用"), strings.Contains(text, "未配置引擎"):
		return errstats.SourceLocal, "engine_unavailable", text
	case strings.Contains(text, "未登录"), strings.Contains(text, "签发 SAT 失败"), strings.Contains(text, "Code 池无可用账号"):
		return errstats.SourceLocal, "pool", text
	case strings.Contains(text, "事件流提前结束"):
		return errstats.SourceStream, "stream_interrupted", text
	case errors.Is(err, context.Canceled), strings.Contains(lower, "context canceled"):
		return "", "", "" // 客户端主动断开，不算上游失败
	case strings.Contains(text, "会话已关闭"), strings.Contains(text, "未找到工具调用"):
		return errstats.SourceLocal, "session", text
	default:
		return errstats.SourceTransport, "transport", text
	}
}

// noteCodeFailure 在 chatMapEngineError 出口补记一次尝试级失败：如果本请求内
// 更细的失败点（parseEngine 的 error/refused 终态、流中断、noise）已经记过，跳过。
func (s *Server) noteCodeFailure(r *http.Request, model string, err error) {
	if s == nil || s.ErrStats == nil || err == nil {
		return
	}
	if r != nil && r.Context().Err() != nil {
		return
	}
	if tr := codeErrTraceOf(r); tr != nil && tr.hasUpstream() {
		return
	}
	src, kind, msg := classifyCodeErr(err)
	if src == "" {
		return
	}
	s.noteCodeAttempt(r, model, errstats.Event{Source: src, Kind: kind, Model: model, Message: msg})
}

// noteStreamEnd 在流式路径事件流关闭（缺失终态 / 引擎退出 / 超时）时记一次尝试级失败。
func (s *Server) noteStreamEnd(r *http.Request, model string, err error) {
	if s == nil || s.ErrStats == nil {
		return
	}
	if r != nil && r.Context().Err() != nil {
		return
	}
	if err == nil {
		s.noteCodeAttempt(r, model, errstats.Event{
			Source: errstats.SourceStream, Kind: "stream_interrupted", Model: model,
			Message: "事件流关闭但未收到 result 终态",
		})
		return
	}
	s.noteCodeFailure(r, model, err)
}

// recordClientHTTP 在请求出口解析 HTTP 错误响应体（固定四键 error 信封）记一条
// 客户端可见错误；上游原始形态取本请求最近一次失败尝试。返回解析出的标准
// error.code（未记录 / 无错误体时为空），供请求日志的 error 列补充语义码。
func (s *Server) recordClientHTTP(r *http.Request, sw *statusWriter, model string) string {
	if sw == nil || sw.status < http.StatusBadRequest {
		return ""
	}
	if r != nil && r.Context().Err() != nil {
		return "" // 客户端已断开，不算一次客户端可见错误
	}
	ce := errstats.ClientEvent{Time: time.Now(), Status: sw.status, Form: errstats.FormHTTP, Model: model}
	var env struct {
		Error struct {
			Message string  `json:"message"`
			Type    string  `json:"type"`
			Param   *string `json:"param"`
			Code    string  `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(sw.errBody, &env) == nil && (env.Error.Code != "" || env.Error.Type != "" || env.Error.Message != "") {
		ce.Message, ce.Type, ce.Code = env.Error.Message, env.Error.Type, env.Error.Code
		if env.Error.Param != nil {
			ce.Param = *env.Error.Param
		}
	} else {
		ce.Message = strings.TrimSpace(string(sw.errBody))
		if ce.Message == "" {
			ce.Message = fmt.Sprintf("HTTP %d", sw.status)
		}
	}
	if tr := codeErrTraceOf(r); tr != nil {
		ce.Upstream = tr.upstream()
	}
	if s != nil && s.ErrStats != nil {
		s.ErrStats.RecordClient(ce)
	}
	return ce.Code
}

// recordClientSSE 记录一条 SSE 流内 error 帧（HTTP 状态仍为 200）。
func (s *Server) recordClientSSE(r *http.Request, model string, pe publicError) {
	if s == nil || s.ErrStats == nil {
		return
	}
	ce := errstats.ClientEvent{
		Time: time.Now(), Status: http.StatusOK, Form: errstats.FormSSEErrorFrame, Model: model,
		Type: pe.Error.Type, Code: pe.Error.Code, Message: pe.Error.Message,
	}
	if pe.Error.Param != nil {
		ce.Param = *pe.Error.Param
	}
	if tr := codeErrTraceOf(r); tr != nil {
		ce.Upstream = tr.upstream()
	}
	s.ErrStats.RecordClient(ce)
}

// setRecAccount 把会话当前绑定的 Code 池账号写入请求日志条目。
func setRecAccount(rec *reqlog.Entry, sess *code.Session) {
	if rec == nil || sess == nil {
		return
	}
	if p := sess.Pick(); p != nil {
		if ref := p.Get(); ref.ID != "" {
			rec.AccountID, rec.AccountLabel = ref.ID, ref.Label
		}
	}
}

// chatTurnAccount 读取 chatSession 当前绑定会话的选号结果（请求收尾时兜底用）。
func chatTurnAccount(turn *chatSessionTurn) codepool.AccountRef {
	if turn == nil {
		return codepool.AccountRef{}
	}
	if cur, _ := turn.get(); cur != nil && cur.sess != nil {
		if p := cur.sess.Pick(); p != nil {
			return p.Get()
		}
	}
	return codepool.AccountRef{}
}

// rejectedEngineEvent 找出引擎 is_error 终态里的「上游拒绝请求」事件
// （sessionThinkingFallback 透明重试前记录尝试级错误用）。
func rejectedEngineEvent(line []byte) (engineEventCompact, bool) {
	for _, ev := range parseEngine(line) {
		if ev.Kind == "error" && ev.Rejected {
			return ev, true
		}
	}
	return engineEventCompact{}, false
}

// codeErrorStats 返回 Code 通道错误分布（进程内聚合，按小时分桶保留 24 小时）。
// 参数 hours=1..24（缺省/越界按 24 处理）；未接线（ErrStats=nil）返回空集。
func (s *Server) codeErrorStats(w http.ResponseWriter, r *http.Request) {
	if !s.codeGuard(w, r) {
		return
	}
	hours := errstats.MaxWindowHours
	if v := r.URL.Query().Get("hours"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			hours = n
		}
	}
	if hours > errstats.MaxWindowHours {
		hours = errstats.MaxWindowHours
	}
	if s.ErrStats == nil {
		writeJSON(w, http.StatusOK, errstats.Snapshot{
			GeneratedAt: time.Now(), WindowHours: hours,
			Entries: []errstats.Entry{}, ClientEntries: []errstats.ClientEntry{},
		})
		return
	}
	writeJSON(w, http.StatusOK, s.ErrStats.Snapshot(hours))
}
