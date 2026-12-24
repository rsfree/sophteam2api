package api

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"net/http"
	"time"

	"github.com/rsfree/sophteam2api/internal/code"
	"github.com/rsfree/sophteam2api/internal/codepool"
	"github.com/rsfree/sophteam2api/internal/errstats"
	"github.com/rsfree/sophteam2api/internal/reqlog"
)

//go:embed code.html
var codeHTML []byte

// codePanel 只吐静态页面；鉴权在接口层（与 /panel 一致）。
func (s *Server) codePanel(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(codeHTML)
}

// registerCode 挂载编码代理（Sophcode 通道）路由。
//
// 边界：这是「官方引擎 + 服务账号凭证」的本地封装，不做多账号调度、
// 不改写引擎行为；权限模式由调用方显式指定，默认 dont_ask。
func (s *Server) registerCode(mux *http.ServeMux, p string) {
	mux.HandleFunc("POST "+p+"/code/run", s.codeRun)
	mux.HandleFunc("GET "+p+"/code/status", s.codeStatus)
	mux.HandleFunc("GET "+p+"/code/models", s.codeModels)
	mux.HandleFunc("GET "+p+"/code/error_stats", s.codeErrorStats)
}

func (s *Server) codeGuard(w http.ResponseWriter, r *http.Request) bool {
	if s.Code == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "编码通道未启用"})
		return false
	}
	if !s.codeAdmin(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "admin 密钥不正确"})
		return false
	}
	return true
}

func (s *Server) codeStatus(w http.ResponseWriter, r *http.Request) {
	if !s.codeGuard(w, r) {
		return
	}
	out := map[string]any{"code": s.Code.Status()}
	if s.SAT != nil {
		out["sat"] = s.SAT.Status()
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) codeModels(w http.ResponseWriter, r *http.Request) {
	if !s.codeGuard(w, r) {
		return
	}
	models, err := s.Code.Catalog(r.Context())
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"models": models, "count": len(models)})
}

// codeRun 以 SSE 逐行转发引擎事件；每条事件的 data 是引擎原始 JSON。
func (s *Server) codeRun(w http.ResponseWriter, r *http.Request) {
	if !s.codeGuard(w, r) {
		return
	}
	var req code.Request
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体不是合法 JSON"})
		return
	}
	start := time.Now()
	rec := reqlog.Entry{At: start, Channel: reqlog.ChannelCode, Path: r.URL.Path, Model: req.Model, Status: http.StatusOK, Stream: true}
	// 选号槽：Stream 取 SAT 时轮询选中账号并 pin 住，收尾写入请求日志。
	streamCtx, pickSlot := codepool.WithPickSlot(r.Context())
	defer func() {
		if ref := pickSlot.Get(); ref.ID != "" {
			rec.AccountID, rec.AccountLabel = ref.ID, ref.Label
		}
		if s.ReqLog == nil {
			return
		}
		rec.LatencyMS = time.Since(start).Milliseconds()
		s.ReqLog.Add(rec)
	}()
	events, errs, err := s.Code.Stream(streamCtx, req)
	if err != nil {
		rec.Status = http.StatusBadRequest
		rec.Error = err.Error()
		if s.ErrStats != nil {
			if src, kind, msg := classifyCodeErr(err); src != "" {
				s.ErrStats.Record(errstats.Event{Source: src, Kind: kind, Model: req.Model, Message: msg})
			}
			s.ErrStats.RecordClient(errstats.ClientEvent{Status: http.StatusBadRequest, Form: errstats.FormHTTP, Model: req.Model, Message: err.Error()})
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	flush := func() {
		if flusher != nil {
			flusher.Flush()
		}
	}
	flush()
	hb := time.NewTicker(30 * time.Second)
	defer hb.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case line, ok := <-events:
			if !ok {
				if err := <-errs; err != nil {
					payload, _ := json.Marshal(map[string]string{"error": err.Error()})
					_, _ = w.Write([]byte("event: error\ndata: " + string(payload) + "\n\n"))
					flush()
				}
				_, _ = w.Write([]byte("event: done\ndata: {}\n\n"))
				flush()
				return
			}
			if bytes.Contains(line, []byte("total_credits")) {
				var probe struct {
					TotalCredits float64 `json:"total_credits"`
				}
				if json.Unmarshal(line, &probe) == nil && probe.TotalCredits > 0 {
					rec.Credits = probe.TotalCredits
				}
			}
			if _, werr := w.Write([]byte("data: " + string(line) + "\n\n")); werr != nil {
				return
			}
			flush()
		case <-hb.C:
			// 心跳，避免中间层把长任务判死
			if _, werr := w.Write([]byte(": ping\n\n")); werr != nil {
				return
			}
			flush()
		}
	}
}
