package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/rsfree/sophteam2api/internal/clientkeys"
)

// registerKeys 挂载「API 密钥」管理（下游调用密钥，sk-…）。
//
// 边界：这里发的是给调用方的**下游钥匙**，可调 /code/v1（推理面）；Code 池里的
// 上游凭证（stkp- / 3ae_ / 服务密钥）与面板管理密钥不在此处曝光。
func (s *Server) registerKeys(mux *http.ServeMux, p string) {
	mux.HandleFunc("GET "+p+"/keys", s.listKeys)
	mux.HandleFunc("POST "+p+"/keys", s.createKey)
	mux.HandleFunc("PATCH "+p+"/keys/{id}", s.patchKey)
	mux.HandleFunc("DELETE "+p+"/keys/{id}", s.deleteKey)
}

func (s *Server) keysGuard(w http.ResponseWriter, r *http.Request) (*clientkeys.Store, bool) {
	if !s.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "admin 密钥不正确"})
		return nil, false
	}
	if s.Keys == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "API 密钥未启用"})
		return nil, false
	}
	return s.Keys, true
}

func (s *Server) listKeys(w http.ResponseWriter, r *http.Request) {
	store, ok := s.keysGuard(w, r)
	if !ok {
		return
	}
	legacy := map[string]any{
		"configured": strings.TrimSpace(s.LocalKey) != "",
		// allow_code：LOCAL_KEY 只在 SOPHTEAM_CODE_ALLOW_LOCAL_KEY=true 时可调 /code/v1。
		"allow_code": s.CodeAllowLocalKey,
	}
	if s.LocalKey != "" {
		legacy["tail"] = tailOf(s.LocalKey, 4)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"keys":             store.List(),
		"stats":            store.Stats(),
		"legacy_local_key": legacy,
		"now":              time.Now().Format(time.RFC3339),
	})
}

func (s *Server) createKey(w http.ResponseWriter, r *http.Request) {
	store, ok := s.keysGuard(w, r)
	if !ok {
		return
	}
	var req struct {
		Name string `json:"name"`
		Note string `json:"note"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req)
	plain, key, err := store.Add(req.Name, req.Note)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":    true,
		"key":   key,
		"token": plain, // 唯一一次明文
		"hint":  "明文只显示这一次；调用 /code/v1 时 Authorization: Bearer <它>",
	})
}

func (s *Server) patchKey(w http.ResponseWriter, r *http.Request) {
	store, ok := s.keysGuard(w, r)
	if !ok {
		return
	}
	var req struct {
		Name    *string `json:"name"`
		Note    *string `json:"note"`
		Enabled *bool   `json:"enabled"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体必须是 JSON"})
		return
	}
	key, found := store.Update(r.PathValue("id"), req.Name, req.Note, req.Enabled)
	if !found {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "密钥不存在"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "key": key})
}

func (s *Server) deleteKey(w http.ResponseWriter, r *http.Request) {
	store, ok := s.keysGuard(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if !store.Remove(id) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "密钥不存在"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id})
}
