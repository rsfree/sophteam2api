package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/rsfree/sophteam2api/internal/modelredirect"
)

// registerRedirects 挂载 /v1 模型重定向管理（面板维护，保存即生效）。
//
// 边界：只作用于 /v1 号池通道（模型重写与 /v1/models 发现）；
// /code/v1 的模型别名是引擎目录的另一套体系，不在此处。
func (s *Server) registerRedirects(mux *http.ServeMux, p string) {
	mux.HandleFunc("GET "+p+"/redirects", s.getRedirects)
	mux.HandleFunc("PUT "+p+"/redirects", s.putRedirects)
}

func (s *Server) redirectsGuard(w http.ResponseWriter, r *http.Request) bool {
	if !s.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "admin 密钥不正确"})
		return false
	}
	if s.Redirects == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "模型重定向未启用"})
		return false
	}
	return true
}

// getRedirects 返回当前规则、旧别名（只读）与上游模型列表（供右侧下拉）。
// 上游目录获取失败不影响页面：models 为空并带回 models_error。
func (s *Server) getRedirects(w http.ResponseWriter, r *http.Request) {
	if !s.redirectsGuard(w, r) {
		return
	}
	models, modelErr := s.upstreamModelIDs(r.Context())
	aliases := s.Aliases
	if aliases == nil {
		aliases = map[string]string{}
	}
	resp := map[string]any{
		"redirects": s.Redirects.List(),
		"count":     s.Redirects.Len(),
		"aliases":   aliases,
		"models":    models,
	}
	if modelErr != "" {
		resp["models_error"] = modelErr
	}
	writeJSON(w, http.StatusOK, resp)
}

// putRedirects 整体替换重定向规则；先校验（含白名单）再落盘，失败不修改现有规则。
func (s *Server) putRedirects(w http.ResponseWriter, r *http.Request) {
	if !s.redirectsGuard(w, r) {
		return
	}
	var req struct {
		Redirects []modelredirect.Rule `json:"redirects"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 512<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体必须是 JSON"})
		return
	}
	// 白名单与 /v1 是同一份：白名单外的目标即便保存成功，请求时也会被 403 拒绝，
	// 这里提前拦下并给出明确提示，而不是让规则看起来「已生效」却永远打不通。
	if len(s.Allowlist) > 0 {
		for _, rule := range req.Redirects {
			to := strings.TrimSpace(rule.To)
			if to != "" && !s.Allowlist[to] {
				writeJSON(w, http.StatusBadRequest, map[string]string{
					"error": fmt.Sprintf("目标 %q 不在模型白名单（SOPHTEAM_MODEL_ALLOWLIST）内，已被拒绝", to),
				})
				return
			}
		}
	}
	rules, err := s.Redirects.Replace(req.Redirects)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "redirects": rules, "count": len(rules)})
}

// upstreamModelIDs 读取上游 /v1/models 的 id 列表（去重、按白名单过滤、字典序）。
// 用号池里的一个可用账号鉴权；任何失败都返回空列表 + 可读原因，绝不阻断面板。
func (s *Server) upstreamModelIDs(ctx context.Context) ([]string, string) {
	if s.Pool == nil || strings.TrimSpace(s.Upstream) == "" {
		return []string{}, "号池或上游未配置"
	}
	acct := s.Pool.Pick("", map[string]bool{})
	if acct == nil {
		return []string{}, "号池无可用账号"
	}
	cctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, acct.Base(s.Upstream)+"/v1/models", nil)
	if err != nil {
		return []string{}, err.Error()
	}
	req.Header.Set("Authorization", "Bearer "+acct.APIKey)
	client := s.Client
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return []string{}, "上游 /v1/models 不可达: " + err.Error()
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return []string{}, fmt.Sprintf("上游 /v1/models 返回 HTTP %d", resp.StatusCode)
	}
	var doc struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		return []string{}, "解析上游模型目录失败: " + err.Error()
	}
	seen := make(map[string]bool, len(doc.Data))
	out := make([]string, 0, len(doc.Data))
	for _, m := range doc.Data {
		id := strings.TrimSpace(m.ID)
		if id == "" || seen[id] {
			continue
		}
		if len(s.Allowlist) > 0 && !s.Allowlist[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool {
		li, lj := strings.ToLower(out[i]), strings.ToLower(out[j])
		if li != lj {
			return li < lj
		}
		return out[i] < out[j]
	})
	return out, ""
}
