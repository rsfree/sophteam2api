package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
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
	mux.HandleFunc("POST "+p+"/code/accounts/usage", s.codeAccountUsage)
	mux.HandleFunc("POST "+p+"/code/accounts", s.codeAccountAdd)
	mux.HandleFunc("PATCH "+p+"/code/accounts/{id}", s.codeAccountPatch)
	mux.HandleFunc("DELETE "+p+"/code/accounts/{id}", s.codeAccountDelete)
	mux.HandleFunc("POST "+p+"/code/accounts/{id}/reset", s.codeAccountReset)
	mux.HandleFunc("POST "+p+"/code/accounts/reset-all", s.codeAccountResetAll)
	mux.HandleFunc("POST "+p+"/code/accounts/{id}/quota", s.codeAccountQuota)
	mux.HandleFunc("POST "+p+"/code/accounts/quota-sync", s.codeAccountQuotaSync)
	mux.HandleFunc("PATCH "+p+"/code/schedule", s.codeSchedule)
}

func (s *Server) codePoolGuard(w http.ResponseWriter, r *http.Request) bool {
	if !s.codeAdmin(r) {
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
	mode, batch := s.CodePool.Schedule()
	accounts, stats := s.CodePool.ListAndStats()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"accounts": accounts,
		"stats":    stats,
		"events":   s.CodePool.Events(100),
		"schedule": map[string]any{"mode": mode, "batch": batch},
	})
}

// codeAccountUsage 单号查询失败只填该行 quota_error，保留其它账号的结果。
func (s *Server) codeAccountUsage(w http.ResponseWriter, r *http.Request) {
	if !s.codePoolGuard(w, r) {
		return
	}
	if err := s.CodePool.RefreshUsage(r.Context()); err != nil {
		writeJSON(w, http.StatusRequestTimeout, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "accounts": s.CodePool.List()})
}

// codeSchedule 更新选号调度策略：mode=fill（紧着一个号刷）| rr（窗口内轮询），
// batch=调度窗口大小（排序最靠前的 batch 个可用账号参与调度，其余休眠）。
// 改完即生效并落盘（code-accounts.json 顶层 mode/batch），重启后仍生效。
func (s *Server) codeSchedule(w http.ResponseWriter, r *http.Request) {
	if !s.codePoolGuard(w, r) {
		return
	}
	var req struct {
		Mode  string `json:"mode"`
		Batch int    `json:"batch"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体不是合法 JSON"})
		return
	}
	if err := s.CodePool.SetSchedule(req.Mode, req.Batch); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	mode, batch := s.CodePool.Schedule()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "schedule": map[string]any{"mode": mode, "batch": batch}})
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
	if q, qerr := s.quotaFromWebSession(ctx, tok); qerr == nil {
		s.CodePool.SetQuota(view.ID, q)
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

// codeAccountResetAll 清全部账号冷却（充值 / 赠金到账后批量解除 402 冷却用）。
func (s *Server) codeAccountResetAll(w http.ResponseWriter, r *http.Request) {
	if !s.codePoolGuard(w, r) {
		return
	}
	n := s.CodePool.ResetAllCooldowns()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "reset": n})
}

func (s *Server) codeCredential(w http.ResponseWriter, r *http.Request) {
	if !s.codeAdmin(r) {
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
		serr := s.SAT.ImportDeviceTokens(cred.AccessToken, cred.RefreshToken, cred.ExpiresAt)
		if s.CodePool != nil {
			s.CodePool.InvalidatePrimaryUsage()
		}
		if serr != nil {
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

// jwtUserID 从 access_token 的 JWT payload 里取 userId（不验签，仅用于匹配账号）。
func jwtUserID(token string) string {
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) < 2 {
		return ""
	}
	seg := parts[1]
	if m := len(seg) % 4; m != 0 {
		seg += strings.Repeat("=", 4-m)
	}
	raw, err := base64.URLEncoding.DecodeString(seg)
	if err != nil {
		raw, err = base64.RawURLEncoding.DecodeString(parts[1])
		if err != nil {
			return ""
		}
	}
	var claims struct {
		UserID json.Number `json:"userId"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&claims); err != nil {
		return ""
	}
	return strings.TrimSpace(claims.UserID.String())
}

// cleanSessionToken 容忍整段 cookie / authorized-token JSON / Bearer 前缀，抠出 access_token。
func cleanSessionToken(raw string) string {
	v := strings.TrimSpace(raw)
	if v == "" {
		return ""
	}
	if i := strings.Index(v, "authorized-token="); i >= 0 {
		rest := v[i+len("authorized-token="):]
		if j := strings.Index(rest, ";"); j >= 0 {
			rest = rest[:j]
		}
		if un, err := url.QueryUnescape(strings.TrimSpace(rest)); err == nil {
			v = un
		}
	}
	if strings.HasPrefix(v, "{") {
		var d map[string]any
		if json.Unmarshal([]byte(v), &d) == nil {
			for _, k := range []string{"accessToken", "access_token", "token"} {
				if sv, ok := d[k].(string); ok && sv != "" {
					return sv
				}
			}
		}
	}
	v = strings.TrimSpace(strings.TrimPrefix(v, "Bearer "))
	return v
}

// quotaFromWebSession 用 Web 会话查账号的额度快照（组织 → REWARD credits + 余额）。
func (s *Server) quotaFromWebSession(ctx context.Context, rawToken string) (codepool.Quota, error) {
	tok := cleanSessionToken(rawToken)
	if tok == "" {
		return codepool.Quota{}, fmt.Errorf("会话为空")
	}
	orgs, err := s.Onboard.Orgs(ctx, tok)
	if err != nil {
		return codepool.Quota{}, fmt.Errorf("读取组织失败: %w", err)
	}
	org, err := pickOrg(orgs, "")
	if err != nil {
		return codepool.Quota{}, err
	}
	pc := &platform.Client{OrgID: org.ID, Fetch: func(ctx context.Context, path string, qv url.Values) (json.RawMessage, error) {
		return s.Onboard.Get(ctx, tok, path, qv)
	}}
	q := codepool.Quota{UserID: jwtUserID(tok), OrgID: org.ID, QuotaAt: time.Now().Format(time.RFC3339)}
	if pa, perr := pc.PlanAccount(ctx); perr == nil && pa != nil {
		q.PlanCode, q.QuotaCredits, q.RemainCredits = pa.PlanCode, pa.QuotaCredits, pa.RemainCredits
	}
	if bal, berr := pc.Balance(ctx); berr == nil && bal != nil {
		q.Balance, q.Gift = bal.CurrentBalance, bal.CurrentGiftBalance
		// 预付余额 = 充值余额 + 赠送余额（可用余额扣掉信控）。租约准入只看这一项。
		prepaid := bal.CurrentBalanceWithoutGift + bal.CurrentGiftBalance
		q.Prepaid = &prepaid
		q.CreditLimit, q.Debt = bal.CreditLimit, bal.CurrentDebt
	}
	if q.PlanCode == "" && q.Balance == 0 {
		return q, fmt.Errorf("未取到套餐/余额（会话可能已失效）")
	}
	return q, nil
}

// codeAccountQuota 用一条 Web 会话刷新某账号的额度快照（REWARD credits / 余额）。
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
	q, err := s.quotaFromWebSession(ctx, tok)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	id := r.PathValue("id")
	if !s.CodePool.SetQuota(id, q) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "账号不存在"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "quota": q})
}

// codeAccountQuotaSync 批量补额度：每行一段 cookie / access_token，按 JWT userId 自动匹配池内账号。
func (s *Server) codeAccountQuotaSync(w http.ResponseWriter, r *http.Request) {
	if !s.codePoolGuard(w, r) {
		return
	}
	if s.Onboard == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "onboard 客户端未启用"})
		return
	}
	var req struct {
		Tokens []string `json:"tokens"`
		Text   string   `json:"text"` // 或直接给多行文本（每行一个）
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体不是合法 JSON"})
		return
	}
	lines := append([]string{}, req.Tokens...)
	for _, ln := range strings.Split(req.Text, "\n") {
		if strings.TrimSpace(ln) != "" {
			lines = append(lines, ln)
		}
	}
	if len(lines) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "没有可用的会话行"})
		return
	}
	if len(lines) > 50 {
		lines = lines[:50]
	}
	type result struct {
		UserID    string  `json:"user_id,omitempty"`
		AccountID string  `json:"account_id,omitempty"`
		Label     string  `json:"label,omitempty"`
		OK        bool    `json:"ok"`
		Error     string  `json:"error,omitempty"`
		Remain    float64 `json:"remain_credits,omitempty"`
		Balance   float64 `json:"balance,omitempty"`
	}
	results := make([]result, 0, len(lines))
	updated := 0
	for _, line := range lines {
		tok := cleanSessionToken(line)
		uid := jwtUserID(tok)
		res := result{UserID: uid}
		if tok == "" || uid == "" {
			res.Error = "无法解析会话（需要带 userId 的 access_token）"
			results = append(results, res)
			continue
		}
		id := s.CodePool.FindByUserID(uid)
		if id == "" {
			res.Error = "未匹配到 Code 池账号（先对该账号点一次「补额度」记录身份）"
			results = append(results, res)
			continue
		}
		ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
		q, err := s.quotaFromWebSession(ctx, tok)
		cancel()
		if err != nil {
			res.AccountID = id
			res.Error = err.Error()
			results = append(results, res)
			continue
		}
		s.CodePool.SetQuota(id, q)
		res.AccountID, res.OK, res.Remain, res.Balance = id, true, q.RemainCredits, q.Balance
		updated++
		results = append(results, res)
	}
	for _, v := range s.CodePool.List() {
		for i := range results {
			if results[i].AccountID == v.ID {
				results[i].Label = v.Label
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "updated": updated, "total": len(results), "results": results})
}
