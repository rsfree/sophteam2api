package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/rsfree/sophteam2api/internal/code"
	"github.com/rsfree/sophteam2api/internal/modelredirect"
)

// registerRedirects 挂载模型重定向管理（面板「模型重定向」，保存即生效）。
//
// 边界：作用于 /code/v1 推理面——客户端写的模型名（from）在进入引擎目录匹配前
// 先改写成 to（引擎目录里的模型名/别名）；/code/v1/models 会把 from 作为虚拟模型
// 条目列出，供客户端发现。规则单跳（to 不能再是另一条规则的 from）。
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

// redirectModel 应用面板「模型重定向」：客户端写的 from 改写成引擎目录里的 to。
// 未命中 / 未启用 / 空名时原样返回（绝不破坏请求）。每次请求取一次快照，保存后
// 下一次请求即生效。
func (s *Server) redirectModel(name string) string {
	if s == nil || s.Redirects == nil || name == "" {
		return name
	}
	if to, ok := s.Redirects.Lookup(name); ok && to != "" {
		return to
	}
	return name
}

// getRedirects 返回当前规则与可选目标（引擎目录里的模型名，供面板下拉）。
// 目录获取失败不影响页面：models 为空并带回 models_error。
func (s *Server) getRedirects(w http.ResponseWriter, r *http.Request) {
	if !s.redirectsGuard(w, r) {
		return
	}
	models, modelErr := s.redirectTargets(r)
	resp := map[string]any{
		"redirects": s.Redirects.List(),
		"count":     s.Redirects.Len(),
		"models":    models,
	}
	if modelErr != "" {
		resp["models_error"] = modelErr
	}
	writeJSON(w, http.StatusOK, resp)
}

// redirectTargets 列出可作为重定向目标的引擎模型名（显示名优先，字典序）。
func (s *Server) redirectTargets(r *http.Request) ([]string, string) {
	if s.Code == nil {
		return []string{}, "引擎未配置"
	}
	models, err := s.codeCatalog(r.Context())
	if err != nil {
		return []string{}, "引擎模型目录不可用: " + err.Error()
	}
	return redirectTargetNames(models), ""
}

func redirectTargetNames(models []code.Model) []string {
	seen := make(map[string]bool, len(models))
	out := make([]string, 0, len(models))
	for _, m := range models {
		id := strings.TrimSpace(displayOrValue(m))
		if id == "" || seen[id] {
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
	return out
}

// matchCatalogTarget 在引擎目录里查目标模型（大小写不敏感，与 /code/v1 匹配口径一致）。
func matchCatalogTarget(models []code.Model, to string) bool {
	lower := strings.ToLower(strings.TrimSpace(to))
	if lower == "" {
		return false
	}
	for _, m := range models {
		if strings.ToLower(strings.TrimSpace(m.DisplayName)) == lower ||
			strings.ToLower(strings.TrimSpace(m.Value)) == lower {
			return true
		}
	}
	return false
}

// putRedirects 整体替换重定向规则；先校验（结构 + 目标必须在引擎目录内）再落盘，
// 失败不修改现有规则。引擎目录不可用时放行保存（只做结构校验），响应带 models_error。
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
	// 先做结构校验（必填/重复/链式），给出明确的行号错误，再做目标校验。
	if _, err := modelredirect.Normalize(req.Redirects); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	modelsErr := ""
	if s.Code != nil {
		models, err := s.codeCatalog(r.Context())
		if err != nil {
			modelsErr = "引擎模型目录不可用，已跳过目标校验: " + err.Error()
		} else {
			for i, rule := range req.Redirects {
				from, to := strings.TrimSpace(rule.From), strings.TrimSpace(rule.To)
				if from == "" && to == "" {
					continue
				}
				if !matchCatalogTarget(models, to) {
					writeJSON(w, http.StatusBadRequest, map[string]string{
						"error": fmt.Sprintf("第 %d 行：目标 %q 不在引擎模型目录内（必须是 /code/v1/models 里的模型名或别名）", i+1, to),
					})
					return
				}
			}
		}
	}
	rules, err := s.Redirects.Replace(req.Redirects)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	resp := map[string]any{"ok": true, "redirects": rules, "count": len(rules)}
	if modelsErr != "" {
		resp["models_error"] = modelsErr
	}
	writeJSON(w, http.StatusOK, resp)
}
