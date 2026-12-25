package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/rsfree/sophteam2api/internal/welfare"
)

// registerWelfare 挂载福利中心管理接口（最小范围：签到 + 领奖 + 提现到余额）。
//
// 全部要求 ADMIN_KEY（s.codeAdmin）；/admin/* 旧别名同样挂载，但公网入口层 404。
func (s *Server) registerWelfare(mux *http.ServeMux, p string) {
	mux.HandleFunc("GET "+p+"/welfare", s.welfareStatus)
	mux.HandleFunc("POST "+p+"/welfare/checkin", s.welfareCheckIn)
	mux.HandleFunc("POST "+p+"/welfare/claim", s.welfareClaim)
	mux.HandleFunc("POST "+p+"/welfare/withdraw", s.welfareWithdraw)
	mux.HandleFunc("POST "+p+"/welfare/daily", s.welfareDaily)
	mux.HandleFunc("POST "+p+"/welfare/session", s.welfareSession)
}

// welfareGuard 统一处理「未授权」「未启用」「未配置会话」三类前置错误。
func (s *Server) welfareGuard(w http.ResponseWriter, r *http.Request) (*welfare.Service, bool) {
	if !s.codeAdmin(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "admin 密钥不正确"})
		return nil, false
	}
	if s.Welfare == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "福利中心未启用"})
		return nil, false
	}
	if !s.Welfare.HasSession() {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": "未配置会话凭证：在面板「福利中心 → 填入凭证」粘贴官网 Web 会话（整段 authorized-token cookie / access_token）",
			"hint":  "POST /panel/api/welfare/session {\"cookie\":\"authorized-token=…\"} 或 {\"access_token\":\"…\",\"refresh_token\":\"…\"}",
		})
		return nil, false
	}
	return s.Welfare, true
}

// welfareFailure 把上游错误按语义映射为 HTTP 状态，并保留 code / request_id 以便对账。
func welfareFailure(w http.ResponseWriter, err error) {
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
			body["hint"] = "会话已失效，请在面板「福利中心 → 填入凭证」更新 Web 会话"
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
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	view, err := svc.Status(ctx)
	if err != nil {
		welfareFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) welfareCheckIn(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.welfareGuard(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	out, err := svc.CheckIn(ctx)
	if err != nil {
		welfareFailure(w, err)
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
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req)
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	if key := strings.TrimSpace(req.TaskKey); key != "" {
		out, err := svc.ClaimTask(ctx, key)
		if err != nil {
			welfareFailure(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": out.OK, "claimed": []welfare.ClaimOutcome{*out}})
		return
	}
	claimed, err := svc.ClaimAll(ctx)
	body := map[string]any{"ok": err == nil, "claimed": claimed}
	if err != nil {
		body["error"] = err.Error()
	}
	writeJSON(w, http.StatusOK, body)
}

// welfareWithdraw 把福利 token 全部提现到组织余额（不可逆）。
// 余额为 0 时不调用上游接口，返回 {ok:false, outcome:{reason:"zero"}}。
func (s *Server) welfareWithdraw(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.welfareGuard(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	out, err := svc.WithdrawIfAny(ctx)
	if err != nil {
		welfareFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": out.OK, "outcome": out})
}

// welfareDaily 一键日常：签到 + 领取全部可领奖励 + 提现到余额。
func (s *Server) welfareDaily(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.welfareGuard(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 120*time.Second)
	defer cancel()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "outcome": svc.RunDaily(ctx)})
}

// welfareSession 填入 / 更新官网 Web 会话（福利 / 余额共用同一套 JWT；refreshToken
// 一次性轮换，刷新后立即写回 data/welfare.json）。
//
// 请求体支持：
//   - {"cookie":"authorized-token=…"} 或 {"access_token":"<整段 cookie / JSON / 纯 token>"}
//   - {"access_token":"…","refresh_token":"…"}
func (s *Server) welfareSession(w http.ResponseWriter, r *http.Request) {
	if !s.codeAdmin(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "admin 密钥不正确"})
		return
	}
	if s.Welfare == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "福利中心未启用"})
		return
	}
	var req struct {
		Cookie       string `json:"cookie"`
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体必须是 JSON"})
		return
	}
	raw := strings.TrimSpace(req.Cookie)
	if raw == "" {
		raw = strings.TrimSpace(req.AccessToken)
	}
	auth := parseWebAuth(raw)
	refresh := strings.TrimSpace(req.RefreshToken)
	if refresh == "" {
		refresh = auth.RefreshToken
	}
	if auth.AccessToken == "" && refresh == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺会话：粘贴官网 authorized-token cookie / access_token"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	if err := s.Welfare.SetSession(ctx, auth.AccessToken, refresh, auth.Expires); err != nil {
		welfareFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "session": s.Welfare.WebSession()})
}
