package api

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/rsfree/sophteam2api/internal/codepool"
	"github.com/rsfree/sophteam2api/internal/platform"
	"github.com/rsfree/sophteam2api/internal/sat"
)

// registerCodeCredential 挂载「code 凭证」独立接口（与号池接入解耦）。
//
// 输入是一条 Web 会话（access_token）——服务端用它替本人确认设备码；
// 输出是 Code 池的 access/refresh（SOPHTEAM_CODE 额度）。save=true 才写入 SAT。
func (s *Server) registerCodeCredential(mux *http.ServeMux, p string) {
	mux.HandleFunc("POST "+p+"/code/credential", s.codeCredential)
	mux.HandleFunc("GET "+p+"/code/accounts", s.codeAccounts)
	mux.HandleFunc("POST "+p+"/code/accounts", s.codeAccountAdd)
	mux.HandleFunc("PATCH "+p+"/code/accounts/{id}", s.codeAccountPatch)
	mux.HandleFunc("DELETE "+p+"/code/accounts/{id}", s.codeAccountDelete)
	mux.HandleFunc("POST "+p+"/code/accounts/{id}/reset", s.codeAccountReset)
	mux.HandleFunc("POST "+p+"/code/accounts/{id}/quota", s.codeAccountQuota)
}

func (s *Server) codePoolGuard(w http.ResponseWriter, r *http.Request) bool {
	if !s.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "admin 密钥不正确"})
		return false
	}
	if s.CodePool == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Code 池未启用"})
		return false
	}
	return true
}

// codeAccounts 列出 Code 池账号（主账号 + 新增账号）。
func (s *Server) codeAccounts(w http.ResponseWriter, r *http.Request) {
	if !s.codePoolGuard(w, r) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"accounts": s.CodePool.List(),
		"stats":    s.CodePool.Stats(),
		"events":   s.CodePool.Events(100),
	})
}

// codeAccountAdd 用 Web 会话换一份 code 凭证并加入 Code 池（不覆盖主 SAT 登录）。
func (s *Server) codeAccountAdd(w http.ResponseWriter, r *http.Request) {
	if !s.codePoolGuard(w, r) {
		return
	}
	if s.Onboard == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "onboard 客户端未启用"})
		return
	}
	var req struct {
		AccessToken string `json:"access_token"`
		Label       string `json:"label"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体不是合法 JSON"})
		return
	}
	tok := strings.TrimSpace(req.AccessToken)
	if tok == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺 access_token：先登录官网，把 Web 会话粘进来"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	cred, err := s.bootstrapCodeCredential(ctx, tok)
	if err != nil {
		status, code, msg, rid := onboardError(err)
		body := map[string]any{"ok": false, "error": msg}
		if code != "" {
			body["code"] = code
		}
		if rid != "" {
			body["request_id"] = rid
		}
		if status != 0 {
			body["upstream"] = status
		}
		if status == http.StatusForbidden {
			body["hint"] = "会话不在「近期认证」窗口（或已过期）：重新走一次手机号 + 验证码登录后再试"
		}
		writeJSON(w, httpStatusFor(err), body)
		return
	}
	label := strings.TrimSpace(req.Label)
	if label == "" {
		label = "code-" + tailOf(cred.AccessToken, 4)
	}
	view, aerr := s.CodePool.AddNew(label, func(sv *sat.Service) error {
		return sv.ImportDeviceTokens(cred.AccessToken, cred.RefreshToken, cred.ExpiresAt)
	})
	if aerr != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": aerr.Error()})
		return
	}
	// 顺手用同一条 Web 会话查一份额度快照（REWARD credits / 余额）写到账号上；
	// 失败不影响入池——面板后续会显示实时用量（code 凭证 /me），额度快照只用于展示剩余。
	if orgs, oerr := s.Onboard.Orgs(ctx, tok); oerr == nil {
		if org, perr := pickOrg(orgs, ""); perr == nil {
			pc := &platform.Client{OrgID: org.ID, Fetch: func(ctx context.Context, path string, qv url.Values) (json.RawMessage, error) {
				return s.Onboard.Get(ctx, tok, path, qv)
			}}
			var q codepool.Quota
			if pa, err := pc.PlanAccount(ctx); err == nil && pa != nil {
				q.PlanCode, q.QuotaCredits, q.RemainCredits = pa.PlanCode, pa.QuotaCredits, pa.RemainCredits
			}
			if bal, err := pc.Balance(ctx); err == nil && bal != nil {
				q.Balance, q.Gift = bal.CurrentBalance, bal.CurrentGiftBalance
			}
			if q.PlanCode != "" || q.Balance > 0 {
				q.QuotaAt = time.Now().Format(time.RFC3339)
				s.CodePool.SetQuota(view.ID, q)
			}
		}
	}
	log.Printf("[code-pool] 新增账号 %s label=%s", view.ID, view.Label)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "account": view})
}

func (s *Server) codeAccountPatch(w http.ResponseWriter, r *http.Request) {
	if !s.codePoolGuard(w, r) {
		return
	}
	var req struct {
		Label   *string `json:"label"`
		Enabled *bool   `json:"enabled"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req)
	id := r.PathValue("id")
	okAny := false
	if req.Enabled != nil {
		if !s.CodePool.SetEnabled(id, *req.Enabled) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "账号不存在"})
			return
		}
		okAny = true
	}
	if req.Label != nil {
		if !s.CodePool.SetLabel(id, *req.Label) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "账号不存在"})
			return
		}
		okAny = true
	}
	if !okAny {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "没有要修改的字段"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) codeAccountDelete(w http.ResponseWriter, r *http.Request) {
	if !s.codePoolGuard(w, r) {
		return
	}
	id := r.PathValue("id")
	if id == "primary" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "主账号不可删除（可在 SAT 通道页操作或禁用）"})
		return
	}
	if !s.CodePool.Remove(id) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "账号不存在"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) codeAccountReset(w http.ResponseWriter, r *http.Request) {
	if !s.codePoolGuard(w, r) {
		return
	}
	if !s.CodePool.ResetCooldown(r.PathValue("id")) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "账号不存在"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) codeCredential(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "admin 密钥不正确"})
		return
	}
	if s.Onboard == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "onboard 客户端未启用"})
		return
	}
	var req struct {
		AccessToken string `json:"access_token"`
		Save        bool   `json:"save"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体不是合法 JSON"})
		return
	}
	tok := strings.TrimSpace(req.AccessToken)
	if tok == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺 access_token：先登录官网，把 Web 会话（localStorage 里的 token）粘进来"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	cred, err := s.bootstrapCodeCredential(ctx, tok)
	if err != nil {
		status, code, msg, rid := onboardError(err)
		body := map[string]any{"ok": false, "error": msg}
		if code != "" {
			body["code"] = code
		}
		if rid != "" {
			body["request_id"] = rid
		}
		if status != 0 {
			body["upstream"] = status
		}
		if status == http.StatusForbidden {
			body["hint"] = "会话不在「近期认证」窗口（或已过期）：重新走一次手机号 + 验证码登录后再取"
		}
		log.Printf("[code-cred] FAIL upstream=%d code=%s rid=%s msg=%q err=%v", status, code, rid, msg, err)
		writeJSON(w, httpStatusFor(err), body)
		return
	}
	saved := false
	if req.Save && s.SAT != nil {
		if serr := s.SAT.ImportDeviceTokens(cred.AccessToken, cred.RefreshToken, cred.ExpiresAt); serr != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "写入 SAT 失败: " + serr.Error()})
			return
		}
		saved = true
	}
	w.Header().Set("Cache-Control", "no-store")
	log.Printf("[code-cred] OK user_code=%s expires=%s saved=%v", cred.UserCode, rfc3339OrEmpty(cred.ExpiresAt), saved)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true,
		"code": map[string]any{
			"access_token":  cred.AccessToken,
			"refresh_token": cred.RefreshToken,
			"expires_at":    rfc3339OrEmpty(cred.ExpiresAt),
			"user_code":     cred.UserCode,
		},
		"saved": saved,
	})
}

// codeAccountQuota 用一条 Web 会话刷新某账号的额度快照（REWARD credits / 余额）。
// 加账号时已自动尝试一次；历史账号或想复查时手动调用。
func (s *Server) codeAccountQuota(w http.ResponseWriter, r *http.Request) {
	if !s.codePoolGuard(w, r) {
		return
	}
	if s.Onboard == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "onboard 客户端未启用"})
		return
	}
	var req struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体不是合法 JSON"})
		return
	}
	tok := strings.TrimSpace(req.AccessToken)
	if tok == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺 access_token（该账号的 Web 会话）"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	orgs, err := s.Onboard.Orgs(ctx, tok)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": "读取组织失败: " + err.Error()})
		return
	}
	org, err := pickOrg(orgs, "")
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	pc := &platform.Client{OrgID: org.ID, Fetch: func(ctx context.Context, path string, qv url.Values) (json.RawMessage, error) {
		return s.Onboard.Get(ctx, tok, path, qv)
	}}
	q := codepool.Quota{PlanCode: "", QuotaAt: time.Now().Format(time.RFC3339)}
	if pa, perr := pc.PlanAccount(ctx); perr == nil && pa != nil {
		q.PlanCode, q.QuotaCredits, q.RemainCredits = pa.PlanCode, pa.QuotaCredits, pa.RemainCredits
	}
	if bal, berr := pc.Balance(ctx); berr == nil && bal != nil {
		q.Balance, q.Gift = bal.CurrentBalance, bal.CurrentGiftBalance
	}
	id := r.PathValue("id")
	if !s.CodePool.SetQuota(id, q) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "账号不存在"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "quota": q})
}
