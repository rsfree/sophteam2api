package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/rsfree/sophteam2api/internal/welfare"
)

// registerWelfare 挂载福利中心路由（签到 / 任务 / 邀请 / 交互会话）。
func (s *Server) registerWelfare(mux *http.ServeMux, p string) {
	mux.HandleFunc("GET "+p+"/welfare", s.welfareStatus)
	mux.HandleFunc("POST "+p+"/welfare/checkin", s.welfareCheckIn)
	mux.HandleFunc("POST "+p+"/welfare/claim", s.welfareClaim)
	mux.HandleFunc("POST "+p+"/welfare/daily", s.welfareDaily)
	mux.HandleFunc("GET "+p+"/welfare/interact", s.welfareInteractStatus)
	mux.HandleFunc("POST "+p+"/welfare/interact", s.welfareInteract)
	mux.HandleFunc("GET "+p+"/welfare/invite", s.welfareInvite)
	mux.HandleFunc("POST "+p+"/welfare/invite/bind", s.welfareBind)
	mux.HandleFunc("POST "+p+"/welfare/session", s.welfareSession)
	mux.HandleFunc("GET "+p+"/welfare/transactions", s.welfareTransactions)
}

// welfareGuard 统一处理「未配置」「未启用」两类前置错误。
func (s *Server) welfareGuard(w http.ResponseWriter, r *http.Request) (*welfare.Service, bool) {
	if !s.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "admin 密钥不正确"})
		return nil, false
	}
	if s.Welfare == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "福利中心未启用"})
		return nil, false
	}
	if !s.Welfare.HasSession() {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": "未配置会话 token：请在面板填入 Web 会话 token / refresh token",
			"hint":  "POST /admin/welfare/session {\"access_token\":\"...\",\"refresh_token\":\"...\"}",
		})
		return nil, false
	}
	return s.Welfare, true
}

// failure 把上游错误按语义映射为 HTTP 状态，并保留 code / request_id 以便对账。
func failure(w http.ResponseWriter, err error) {
	var ae *welfare.APIError
	if errors.As(err, &ae) {
		body := map[string]any{
			"error":      ae.Message,
			"code":       ae.Code,
			"request_id": ae.RequestID,
			"upstream":   ae.HTTPStatus,
		}
		switch {
		case ae.AuthRelated():
			body["hint"] = "会话已失效，请更新 access_token / refresh_token"
			writeJSON(w, http.StatusUnauthorized, body)
		case ae.HTTPStatus == http.StatusUnprocessableEntity:
			writeJSON(w, http.StatusConflict, body)
		default:
			writeJSON(w, http.StatusBadGateway, body)
		}
		return
	}
	writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
}

func (s *Server) welfareStatus(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.welfareGuard(w, r)
	if !ok {
		return
	}
	view, err := svc.Status(r.Context())
	if err != nil {
		failure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) welfareCheckIn(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.welfareGuard(w, r)
	if !ok {
		return
	}
	out, err := svc.CheckIn(r.Context())
	if err != nil {
		failure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "outcome": out})
}

func (s *Server) welfareClaim(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.welfareGuard(w, r)
	if !ok {
		return
	}
	var req struct {
		TaskKey string `json:"task_key"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	if key := strings.TrimSpace(req.TaskKey); key != "" {
		out, err := svc.ClaimTask(r.Context(), key)
		if err != nil {
			failure(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": out.OK, "claimed": []welfare.ClaimOutcome{*out}})
		return
	}
	claimed, err := svc.ClaimAll(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      err == nil,
		"claimed": claimed,
		"error":   errString(err),
	})
}

func (s *Server) welfareDaily(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.welfareGuard(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "outcome": svc.RunDaily(r.Context())})
}

func (s *Server) welfareInteractStatus(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.welfareGuard(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"session": svc.SessionStatus()})
}

func (s *Server) welfareInteract(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.welfareGuard(w, r)
	if !ok {
		return
	}
	var req struct {
		Action    string `json:"action"`
		Minutes   int    `json:"minutes"`
		TargetSec int    `json:"target_sec"`
		Model     string `json:"model"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体必须是 JSON"})
		return
	}
	if req.Action == "stop" {
		svc.StopInteract()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "session": svc.SessionStatus()})
		return
	}
	target := req.TargetSec
	if target == 0 {
		target = req.Minutes * 60
	}
	if target == 0 {
		target = 180
	}
	view, err := svc.StartInteract(r.Context(), target, req.Model)
	if err != nil {
		if strings.Contains(err.Error(), "已有交互会话") {
			writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error(), "session": view})
			return
		}
		if view == nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "session": view})
}

func (s *Server) welfareInvite(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.welfareGuard(w, r)
	if !ok {
		return
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	size, _ := strconv.Atoi(r.URL.Query().Get("size"))
	writeJSON(w, http.StatusOK, svc.Invite(r.Context(), page, size))
}

func (s *Server) welfareBind(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.welfareGuard(w, r)
	if !ok {
		return
	}
	var req struct {
		Code    string `json:"code"`
		Confirm bool   `json:"confirm"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体必须是 JSON"})
		return
	}
	if !req.Confirm {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "绑定邀请码不可逆，需显式 confirm=true"})
		return
	}
	if err := svc.BindInviteCode(r.Context(), strings.TrimSpace(req.Code)); err != nil {
		failure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) welfareSession(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "admin 密钥不正确"})
		return
	}
	if s.Welfare == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "福利中心未启用"})
		return
	}
	var req struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体必须是 JSON"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	if err := s.Welfare.SetSession(ctx, strings.TrimSpace(req.AccessToken), strings.TrimSpace(req.RefreshToken)); err != nil {
		failure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) welfareTransactions(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.welfareGuard(w, r)
	if !ok {
		return
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	size, _ := strconv.Atoi(r.URL.Query().Get("size"))
	items, err := svc.Transactions(r.Context(), page, size)
	if err != nil {
		failure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"transactions": items})
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
