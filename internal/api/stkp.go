package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

// stkp 套餐密钥导出（不接入号池，仅按 Web 会话查出来供别处使用）。
//
// 背景：套餐密钥（stkp-）属于号池（/v1）体系，本服务已只保留 Code 池，不再维护
// 号池；但批量导入账号时常需要顺手把每个账号的 stkp 明文导出来备用，因此保留
// 这条只读导出接口（面板不放入口）。
//
// 链路：Web 会话 access_token → 组织列表（可传 org_id 指定）→
// GET /api/orgs/{id}/token-plan/keys + POST …/reveal（实测「近期认证」窗口内直接
// 200 返回明文，窗口外 403 SUDO_REQUIRED）→ 原样返回。
func (s *Server) registerStkp(mux *http.ServeMux, p string) {
	mux.HandleFunc("POST "+p+"/stkp", s.stkpExport)
}

func (s *Server) stkpExport(w http.ResponseWriter, r *http.Request) {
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
		OrgID       string `json:"org_id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体不是合法 JSON"})
		return
	}
	tok := cleanSessionToken(req.AccessToken)
	if tok == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺 access_token：先登录官网，把 Web 会话粘进来"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()

	orgs, err := s.Onboard.Orgs(ctx, tok)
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
		writeJSON(w, httpStatusFor(err), body)
		return
	}
	org, err := pickOrg(orgs, strings.TrimSpace(req.OrgID))
	if err != nil {
		_, code, msg, _ := onboardError(err)
		body := map[string]any{"ok": false, "error": msg}
		if code != "" {
			body["code"] = code
		}
		writeJSON(w, httpStatusFor(err), body)
		return
	}
	keys, err := s.Onboard.PlanKeys(ctx, tok, org.ID)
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
		writeJSON(w, httpStatusFor(err), body)
		return
	}
	revealed := 0
	for _, k := range keys {
		if k.Revealed {
			revealed++
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"org":      org,
		"keys":     keys,
		"count":    len(keys),
		"revealed": revealed,
	})
}
