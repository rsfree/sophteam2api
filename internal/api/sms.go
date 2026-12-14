package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/rsfree/sophteam2api/internal/sms"
)

// registerSMS 挂载接码平台（豪猪）代理接口：取号 / 收码 / 释放 / 拉黑 / 余额。
//
// 边界：只做「收短信」。触发目标站发码（官网登录页的阿里云验证）不在本层。
func (s *Server) registerSMS(mux *http.ServeMux, p string) {
	mux.HandleFunc("GET "+p+"/sms/summary", s.smsSummary)
	mux.HandleFunc("POST "+p+"/sms/rent", s.smsRent)
	mux.HandleFunc("POST "+p+"/sms/code", s.smsCode)
	mux.HandleFunc("POST "+p+"/sms/release", s.smsRelease)
	mux.HandleFunc("POST "+p+"/sms/blacklist", s.smsBlacklist)
}

func (s *Server) smsGuard(w http.ResponseWriter, r *http.Request) (*sms.Client, bool) {
	if !s.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "admin 密钥不正确"})
		return nil, false
	}
	if s.SMS == nil || !s.SMS.Configured() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "接码平台未配置：填 SOPHTEAM_SMS_USER / SOPHTEAM_SMS_PASS / SOPHTEAM_SMS_SID",
		})
		return nil, false
	}
	return s.SMS, true
}

func (s *Server) smsSummary(w http.ResponseWriter, r *http.Request) {
	c, ok := s.smsGuard(w, r)
	if !ok {
		return
	}
	ctx, cancel := contextWithTimeout(r, 20*time.Second)
	defer cancel()
	sum, err := c.Summary(ctx)
	if err != nil {
		writeSMSError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "money": sum.Money, "num": sum.Num, "sid": c.DefaultSID()})
}

func (s *Server) smsRent(w http.ResponseWriter, r *http.Request) {
	c, ok := s.smsGuard(w, r)
	if !ok {
		return
	}
	var req struct {
		SID        string `json:"sid"`
		ISP        string `json:"isp"`
		Province   string `json:"province"`
		Ascription string `json:"ascription"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req)
	ctx, cancel := contextWithTimeout(r, 25*time.Second)
	defer cancel()
	num, err := c.Rent(ctx, sms.RentOptions{SID: req.SID, ISP: req.ISP, Province: req.Province, Ascription: req.Ascription})
	if err != nil {
		writeSMSError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "number": num})
}

func (s *Server) smsCode(w http.ResponseWriter, r *http.Request) {
	c, ok := s.smsGuard(w, r)
	if !ok {
		return
	}
	var req struct {
		Phone string `json:"phone"`
		SID   string `json:"sid"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil || strings.TrimSpace(req.Phone) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺 phone"})
		return
	}
	ctx, cancel := contextWithTimeout(r, 20*time.Second)
	defer cancel()
	msg, err := c.Code(ctx, strings.TrimSpace(req.Phone), req.SID)
	if err != nil {
		writeSMSError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "code": msg.Code, "sms": msg.SMS})
}

func (s *Server) smsRelease(w http.ResponseWriter, r *http.Request) {
	s.smsAction(w, r, false)
}

func (s *Server) smsBlacklist(w http.ResponseWriter, r *http.Request) {
	s.smsAction(w, r, true)
}

func (s *Server) smsAction(w http.ResponseWriter, r *http.Request, black bool) {
	c, ok := s.smsGuard(w, r)
	if !ok {
		return
	}
	var req struct {
		Phone string `json:"phone"`
		SID   string `json:"sid"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil || strings.TrimSpace(req.Phone) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺 phone"})
		return
	}
	ctx, cancel := contextWithTimeout(r, 20*time.Second)
	defer cancel()
	var err error
	if black {
		err = c.Blacklist(ctx, strings.TrimSpace(req.Phone), req.SID)
	} else {
		err = c.Release(ctx, strings.TrimSpace(req.Phone), req.SID)
	}
	if err != nil {
		writeSMSError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func contextWithTimeout(r *http.Request, d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(r.Context(), d)
}

func writeSMSError(w http.ResponseWriter, err error) {
	if errors.Is(err, sms.ErrNoCode) {
		// 202 让客户端知道「还没来码」而不是失败
		writeJSON(w, http.StatusAccepted, map[string]any{"ok": false, "pending": true, "error": "暂未收到验证码"})
		return
	}
	var ae *sms.APIError
	if errors.As(err, &ae) {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": ae.Error(), "platform_code": ae.Code})
		return
	}
	writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
}
