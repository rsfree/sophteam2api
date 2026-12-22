package api

import (
	"context"
	"log"

	"github.com/rsfree/sophteam2api/internal/code"
)

// 思考参数兜底：上游不支持「关闭思考」时静默成功。
//
// 背景（2026-12-22 线上逐别名探测）：/code/v1 把 thinking=disabled 映射为引擎
// 的 `--thinking disabled`。以下别名上游直接拒绝（result is_error=true、
// error_code=500、errors=["The model service rejected this request. …"]，
// 0 次推理、0 credits）：
//
//	mmodel        MiniMax-M3.1-Flash
//	mmodel_latest MiniMax-M4
//	gmodel_latest GLM-5.4
//	smodel        Sonus
//	cmodel        Cantus
//
// 其余别名（auto/ultimate/fast/efficient/qmodel_*/qfmodel/jmodel/kmodel*/gmodel/
// gfmodel/dmode/dfmodel/xmodel）接受该参数；其中 auto/fast/jmodel/xmodel 仍会产出
// 思考内容（上游忽略，不报错）。
//
// 策略：客户端显式要求 disabled 但模型不支持时，不报错、不提示，静默去掉思考
// 参数并按模型默认行为执行（相当于忽略该开关），响应与普通成功响应完全一致。
// 已知别名走上面的静态表；未列出的别名首次被上游拒绝时自动去掉思考参数重试
// 一次并记入按 Server 实例的缓存（失败的那次 0 credits），对客户端透明。

// seededThinkingRejects 是实测上游拒绝 --thinking disabled 的引擎别名。
var seededThinkingRejects = map[string]bool{
	"mmodel":        true,
	"mmodel_latest": true,
	"gmodel_latest": true,
	"smodel":        true,
	"cmodel":        true,
}

// hasThinkingParams 判断请求是否携带了思考控制参数。
func hasThinkingParams(req code.Request) bool {
	return req.Thinking != "" || req.ThinkingBudget > 0 || req.ReasoningEffort != ""
}

// thinkingRejected 判断该模型别名是否不支持关闭思考。
func (s *Server) thinkingRejected(alias string) bool {
	if seededThinkingRejects[alias] {
		return true
	}
	s.thinkingRejectMu.Lock()
	defer s.thinkingRejectMu.Unlock()
	return s.thinkingRejects[alias]
}

// markThinkingRejected 记录一次「上游拒绝思考参数」观测，后续请求直接忽略。
func (s *Server) markThinkingRejected(alias string) {
	if seededThinkingRejects[alias] {
		return
	}
	s.thinkingRejectMu.Lock()
	defer s.thinkingRejectMu.Unlock()
	if s.thinkingRejects == nil {
		s.thinkingRejects = map[string]bool{}
	}
	s.thinkingRejects[alias] = true
}

// dropUnsupportedThinking 在已知模型不支持关闭思考时静默移除 disabled。
// 返回 true 表示发生了忽略（调用方已记录日志）。
func (s *Server) dropUnsupportedThinking(alias string, req *code.Request) bool {
	if req.Thinking != "disabled" || !s.thinkingRejected(alias) {
		return false
	}
	req.Thinking, req.ThinkingBudget, req.ReasoningEffort = "", 0, ""
	return true
}

// openChatStream 启动非工具路径的引擎流；请求带思考参数时支持上游拒绝后的
// 静默重试（去掉思考参数再来一次）。
func (s *Server) openChatStream(ctx context.Context, req code.Request, model string) (<-chan []byte, <-chan error, error) {
	events, errs, err := s.Code.Stream(ctx, req)
	if err != nil || !hasThinkingParams(req) {
		return events, errs, err
	}
	ev, er := s.streamWithThinkingFallback(ctx, events, errs, req, model)
	return ev, er, nil
}

// streamWithThinkingFallback 转发引擎事件流；若在尚未向客户端输出任何正文前
// 观测到「上游拒绝」终态，则丢弃该终态行，去掉思考参数重新启动引擎并继续转发。
// 引擎在拒绝前只会发一条 synthetic 错误通知 assistant 文本（parseEngine 已抑制），
// 所以重试对 SSE 帧序列和客户端完全透明。
func (s *Server) streamWithThinkingFallback(ctx context.Context, firstEvents <-chan []byte, firstErrs <-chan error, req code.Request, model string) (<-chan []byte, <-chan error) {
	out := make(chan []byte, 64)
	outErr := make(chan error, 1)
	go func() {
		defer close(out)
		events, errs := firstEvents, firstErrs
		cur := req
		retried := false
		for {
			rejected := false
			for line := range events {
				if !retried && isRejectedStreamLine(line) {
					rejected = true
					break
				}
				select {
				case out <- line:
				case <-ctx.Done():
					// 客户端断开：排空旧流，避免引擎输出协程阻塞。
					for range events {
					}
					<-errs
					outErr <- ctx.Err()
					return
				}
			}
			if rejected {
				// 丢弃拒绝终态及其后的行，等旧引擎退出。
				for range events {
				}
			}
			err := <-errs
			if rejected && !retried {
				retried = true
				s.markThinkingRejected(model)
				log.Printf("[chat] model=%s thinking params rejected by upstream; retrying without thinking", model)
				cur.Thinking, cur.ThinkingBudget, cur.ReasoningEffort = "", 0, ""
				ev2, er2, serr := s.Code.Stream(ctx, cur)
				if serr != nil {
					outErr <- serr
					return
				}
				events, errs = ev2, er2
				continue
			}
			outErr <- err
			return
		}
	}()
	return out, outErr
}

// isRejectedStreamLine 判断一行引擎事件是否为「上游拒绝」的 is_error 终态。
func isRejectedStreamLine(line []byte) bool {
	for _, ev := range parseEngine(line) {
		if ev.Kind == "error" && ev.Rejected {
			return true
		}
	}
	return false
}
