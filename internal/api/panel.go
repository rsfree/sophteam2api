package api

import (
	_ "embed"
	"net/http"
)

//go:embed panel.html
var panelHTML []byte

func (s *Server) panel(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "admin 密钥不正确"})
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(panelHTML)
}
