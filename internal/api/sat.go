package api

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/rsfree/sophteam2api/internal/sat"
)

// registerSAT 挂载设备授权与租约管理路由。
//
// 边界：这里只做「单账号设备授权 / 租约 / 凭证」，不批量注册、不代收验证码。
// 设备授权必须由账号本人打开 verification_uri 点击确认，服务端只负责轮询结果。
func (s *Server) registerSAT(mux *http.ServeMux, p string) {
	mux.HandleFunc("GET "+p+"/sat", s.satStatus)
	mux.HandleFunc("POST "+p+"/sat/device", s.satDeviceStart)
	mux.HandleFunc("POST "+p+"/sat/device/poll", s.satDevicePoll)
	mux.HandleFunc("POST "+p+"/sat/login", s.satLogin)
	mux.HandleFunc("POST "+p+"/sat/refresh", s.satRefresh)
	mux.HandleFunc("POST "+p+"/sat/lease", s.satLease)
	mux.HandleFunc("DELETE "+p+"/sat/lease", s.satRelease)
	mux.HandleFunc("POST "+p+"/sat/token", s.satToken)
}

func (s *Server) satGuard(w http.ResponseWriter, r *http.Request) (*sat.Service, bool) {
	if !s.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "admin 密钥不正确"})
		return nil, false
	}
	if s.SAT == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "SAT 通道未启用"})
		return nil, false
	}
	return s.SAT, true
}

func (s *Server) satStatus(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.satGuard(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": svc.Status(),
		"paths": map[string]string{
			"inference": "/sat/v1/chat/completions",
			"models":    "/sat/v1/models",
		},
	})
}

func (s *Server) satDeviceStart(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.satGuard(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	start, err := svc.StartDevice(ctx)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	// 不隐藏 device_code：兑换它需要同一账号在浏览器完成授权，泄露面有限；
	// 但响应只回给持有 admin key 的调用方。
	writeJSON(w, http.StatusOK, map[string]any{
		"device_code": start.DeviceCode,
		"user_code":   start.UserCode,
		"verify_url":  start.VerificationURIComplete,
		"expires_in":  start.ExpiresIn,
		"interval":    start.Interval,
		"next":        "浏览器打开 verify_url 并确认后，POST 同前缀的 /sat/device/poll",
	})
}

func (s *Server) satDevicePoll(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.satGuard(w, r)
	if !ok {
		return
	}
	var req struct {
		DeviceCode string `json:"device_code"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体不是合法 JSON"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if err := svc.PollDevice(ctx, req.DeviceCode); err != nil {
		if sat.IsPending(err) {
			writeJSON(w, http.StatusOK, map[string]any{"status": "pending", "message": "等待账号本人在浏览器确认"})
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "authorized", "sat": svc.Status()})
}

// satLogin 阻塞式兑换：内部按 interval 轮询，最多等 wait_seconds（默认 120，上限 540）。
// 适合「一次 HTTP 调用拿到登录结果」的场景。
func (s *Server) satLogin(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.satGuard(w, r)
	if !ok {
		return
	}
	var req struct {
		DeviceCode  string `json:"device_code"`
		WaitSeconds int    `json:"wait_seconds"`
		Interval    int    `json:"interval"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体不是合法 JSON"})
		return
	}
	if req.DeviceCode == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "device_code 不能为空"})
		return
	}
	if req.WaitSeconds <= 0 {
		req.WaitSeconds = 120
	}
	if req.WaitSeconds > 540 {
		req.WaitSeconds = 540
	}
	if req.Interval <= 0 {
		req.Interval = 5
	}
	deadline := time.Now().Add(time.Duration(req.WaitSeconds) * time.Second)
	for {
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		err := svc.PollDevice(ctx, req.DeviceCode)
		cancel()
		if err == nil {
			writeJSON(w, http.StatusOK, map[string]any{"status": "authorized", "sat": svc.Status()})
			return
		}
		if !sat.IsPending(err) {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		if time.Now().Add(time.Duration(req.Interval) * time.Second).After(deadline) {
			writeJSON(w, http.StatusGatewayTimeout, map[string]any{
				"status":  "pending",
				"message": "等待超时，授权完成后可再调用一次",
			})
			return
		}
		select {
		case <-r.Context().Done():
			writeJSON(w, http.StatusRequestTimeout, map[string]string{"error": "客户端已断开"})
			return
		case <-time.After(time.Duration(req.Interval) * time.Second):
		}
	}
}

func (s *Server) satRefresh(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.satGuard(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if err := svc.Refresh(ctx); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "refreshed", "sat": svc.Status()})
}

func (s *Server) satLease(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.satGuard(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	lease, err := svc.EnsureLease(ctx)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"lease": lease, "sat": svc.Status()})
}

func (s *Server) satRelease(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.satGuard(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if err := svc.Release(ctx); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "released", "sat": svc.Status()})
}

// satToken 仅在管理面暴露：返回当前 SAT 明文，便于排查与自测。
func (s *Server) satToken(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.satGuard(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	tok, err := svc.SAT(ctx)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"token": tok, "sat": svc.Status()})
}
