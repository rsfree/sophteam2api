package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/rsfree/sophteam2api/internal/sessions"
)

// registerSessions 挂载会话池与增长域路由。
//
// 边界：本模块只做「会话导入 / 探活 / 刷新 / 只读增长档案 / 单次显式领取」，
// 不做批量注册、不代收验证码、不跨会话自动绑码。
func (s *Server) registerSessions(mux *http.ServeMux, p string) {
	mux.HandleFunc("GET "+p+"/sessions", s.listSessions)
	mux.HandleFunc("POST "+p+"/sessions", s.importSession)
	mux.HandleFunc("POST "+p+"/sessions/import/batch", s.importSessionsBatch)
	mux.HandleFunc("POST "+p+"/sessions/probe", s.probeAllSessions)
	mux.HandleFunc("DELETE "+p+"/sessions/{id}", s.removeSession)
	mux.HandleFunc("POST "+p+"/sessions/{id}/probe", s.probeSession)
	mux.HandleFunc("POST "+p+"/sessions/{id}/refresh", s.refreshSession)
	mux.HandleFunc("GET "+p+"/growth", s.growthStatus)
	mux.HandleFunc("POST "+p+"/growth/claim", s.growthClaim)
}

func (s *Server) sessionsGuard(w http.ResponseWriter, r *http.Request) (*sessions.Store, bool) {
	if !s.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "admin 密钥不正确"})
		return nil, false
	}
	if s.Sessions == nil || s.TeamClient == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "会话池未启用"})
		return nil, false
	}
	return s.Sessions, true
}

func (s *Server) listSessions(w http.ResponseWriter, r *http.Request) {
	store, ok := s.sessionsGuard(w, r)
	if !ok {
		return
	}
	views, stats := store.List()
	writeJSON(w, http.StatusOK, map[string]any{
		"sessions": views,
		"stats":    stats,
		"now":      time.Now().Format(time.RFC3339),
	})
}

type importSessionRequest struct {
	Text         string `json:"text"`
	Token        string `json:"token"`
	RefreshToken string `json:"refresh_token"`
	Note         string `json:"note"`
}

func (s *Server) importSession(w http.ResponseWriter, r *http.Request) {
	store, ok := s.sessionsGuard(w, r)
	if !ok {
		return
	}
	var req importSessionRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体不是合法 JSON"})
		return
	}
	text := strings.TrimSpace(req.Text)
	if text == "" {
		text = strings.TrimSpace(req.Token)
	}
	if text == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "缺少凭据",
			"hint":  `传 {"text":"<localStorage 里的整段 JSON>"} 或 {"token":"…","refresh_token":"…"}`,
		})
		return
	}
	item, created, err := store.Import(text, strings.TrimSpace(req.Note))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if req.RefreshToken != "" {
		store.SetRefresh(item.ID, req.RefreshToken)
	}
	_ = store.Save()

	// 幂等：已存在的会话不产生任何上游调用（重复导入按指纹增量）。
	if !created {
		view, _ := store.Get(item.ID)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "created": false, "id": view.ID,
			"probe": sessions.ProbeResult{State: view.State, Reason: view.Reason},
			"note":  "该会话已存在，未重复探活",
		})
		return
	}

	probe := s.TeamClient.Probe(r.Context(), item.Token)
	store.MarkProbes(map[string]sessions.ProbeResult{item.ID: probe})
	_ = store.Save()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "created": true, "id": item.ID,
		"probe": probe, "fingerprint": item.ID, "token_tail": tailOf(item.Token, 4),
	})
}

func (s *Server) removeSession(w http.ResponseWriter, r *http.Request) {
	store, ok := s.sessionsGuard(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if !store.Remove(id) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "会话不存在"})
		return
	}
	_ = store.Save()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id})
}

func (s *Server) probeSession(w http.ResponseWriter, r *http.Request) {
	store, ok := s.sessionsGuard(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	token, _, found := store.Tokens(id)
	if !found {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "会话不存在"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	res := s.TeamClient.Probe(ctx, token)
	store.MarkProbes(map[string]sessions.ProbeResult{id: res})
	_ = store.Save()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id, "probe": res})
}

// probeAllSessions 并发探活，上限 4：会话池巡检不该把上游打穿，也不该互相拖慢。
func (s *Server) probeAllSessions(w http.ResponseWriter, r *http.Request) {
	store, ok := s.sessionsGuard(w, r)
	if !ok {
		return
	}
	views, _ := store.List()
	results := make(map[string]sessions.ProbeResult, len(views))
	var mu sync.Mutex
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for _, v := range views {
		token, _, found := store.Tokens(v.ID)
		if !found {
			continue
		}
		wg.Add(1)
		go func(id, token string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
			defer cancel()
			res := s.TeamClient.Probe(ctx, token)
			mu.Lock()
			results[id] = res
			mu.Unlock()
		}(v.ID, token)
	}
	wg.Wait()
	store.MarkProbes(results)
	_ = store.Save()
	after, stats := store.List()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"probed":   len(results),
		"stats":    stats,
		"sessions": after,
	})
}

func (s *Server) refreshSession(w http.ResponseWriter, r *http.Request) {
	store, ok := s.sessionsGuard(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	token, refresh, found := store.Tokens(id)
	if !found {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "会话不存在"})
		return
	}
	if refresh == "" {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": "该会话没有 refresh token",
			"hint":  "重新粘贴 localStorage 里的整段 JSON（含 refreshToken）",
		})
		return
	}
	// refresh token 一次性轮换：若这份会话与福利中心的主会话是同一个账号，
	// 两边各自续期会互相作废。此时只允许走福利页，避免把生产会话打挂。
	if s.Welfare != nil {
		if wtoken, _, _ := s.Welfare.Client().Tokens(); wtoken != "" && wtoken == token {
			writeJSON(w, http.StatusConflict, map[string]string{
				"error": "该会话由福利中心持有，禁止在此刷新",
				"hint":  "refresh token 一次性轮换，两处续期会互相作废；请在福利页签更新会话",
			})
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	newToken, newRefresh, exp, err := s.TeamClient.Refresh(ctx, refresh)
	if err != nil {
		var ae *sessions.APIError
		if errors.As(err, &ae) {
			writeJSON(w, http.StatusBadGateway, map[string]any{
				"error": ae.Message, "code": ae.Code, "upstream": ae.HTTPStatus,
				"request_id": ae.RequestID, "raw": string(ae.Raw),
			})
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	store.Rotate(id, newToken, newRefresh, exp)
	_ = store.Save()
	probe := s.TeamClient.Probe(ctx, newToken)
	store.MarkProbes(map[string]sessions.ProbeResult{id: probe})
	_ = store.Save()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "id": id, "token_tail": tailOf(newToken, 4),
		"expires_at": exp, "probe": probe,
	})
}

func (s *Server) growthStatus(w http.ResponseWriter, r *http.Request) {
	store, ok := s.sessionsGuard(w, r)
	if !ok {
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("session"))
	if id == "" {
		views, _ := store.List()
		if len(views) == 1 {
			id = views[0].ID
		} else {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error": "需要 session 参数（多个会话时必须显式指定）",
			})
			return
		}
	}
	token, _, found := store.Tokens(id)
	if !found {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "会话不存在"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	g, err := s.TeamClient.Growth(ctx, token)
	if err != nil {
		var ae *sessions.APIError
		if errors.As(err, &ae) {
			code := http.StatusBadGateway
			if ae.HTTPStatus == http.StatusUnauthorized {
				code = http.StatusUnauthorized
			}
			writeJSON(w, code, map[string]any{
				"error": ae.Message, "code": ae.Code, "upstream": ae.HTTPStatus,
				"request_id": ae.RequestID,
			})
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	store.SetGrowth(id, g.InviteCode)
	_ = store.Save()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"session":  id,
		"growth":   g,
		"deadline": g.ClaimDeadline().Format(time.RFC3339),
	})
}

var inviteCodeRe = regexp.MustCompile(`^[A-Za-z0-9_-]{4,64}$`)

func (s *Server) growthClaim(w http.ResponseWriter, r *http.Request) {
	store, ok := s.sessionsGuard(w, r)
	if !ok {
		return
	}
	var req struct {
		Session string `json:"session"`
		Kind    string `json:"kind"`
		Code    string `json:"code"`
		Confirm bool   `json:"confirm"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体不是合法 JSON"})
		return
	}
	if !req.Confirm {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "领取不可逆，必须显式传 confirm=true",
			"hint":  "一次只能领一个码；同手机号只能领一次",
		})
		return
	}
	kind := strings.TrimSpace(req.Kind)
	if kind == "" {
		kind = "invite"
	}
	if kind != "invite" && kind != "kol" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "kind 只能是 invite 或 kol"})
		return
	}
	code := strings.TrimSpace(req.Code)
	if !inviteCodeRe.MatchString(code) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "邀请码格式不正确"})
		return
	}
	id := strings.TrimSpace(req.Session)
	if id == "" {
		views, _ := store.List()
		if len(views) == 1 {
			id = views[0].ID
		} else {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "需要 session 参数"})
			return
		}
	}
	token, _, found := store.Tokens(id)
	if !found {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "会话不存在"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	raw, err := s.TeamClient.Claim(ctx, token, kind, code)
	if err != nil {
		var ae *sessions.APIError
		if errors.As(err, &ae) {
			status := http.StatusBadGateway
			switch ae.HTTPStatus {
			case http.StatusUnauthorized:
				status = http.StatusUnauthorized
			case http.StatusNotFound, http.StatusConflict, http.StatusUnprocessableEntity:
				status = http.StatusConflict
			case http.StatusTooManyRequests:
				status = http.StatusTooManyRequests
			}
			writeJSON(w, status, map[string]any{
				"error": ae.Message, "code": ae.Code, "upstream": ae.HTTPStatus,
				"request_id": ae.RequestID, "raw": string(ae.Raw),
			})
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	outcome := sessions.ClaimStrings(raw)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "session": id, "code": code, "kind": kind,
		"outcome": outcome, "raw": raw,
	})
}

func tailOf(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

// importSessionsBatch 批量导入 Web 会话。逐条返回结果，不整批回滚。
//
// 一批里有一两个坏行是常态：整批失败会逼用户重贴全部，也让「哪行坏了」
// 无从判断。重复导入按 token 指纹幂等，不产生上游调用。
func (s *Server) importSessionsBatch(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "admin 密钥不正确"})
		return
	}
	store := s.Sessions
	if store == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "会话池未启用"})
		return
	}
	var req struct {
		Text string `json:"text"`
		Note string `json:"note"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体解析失败"})
		return
	}
	if strings.TrimSpace(req.Text) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺少 text（每行一条凭据，支持 JSON 或 token=…）"})
		return
	}
	results := store.ImportBatch(req.Text, strings.TrimSpace(req.Note))
	_ = store.Save()

	okCount, createdCount := 0, 0
	for _, it := range results {
		if it.OK {
			okCount++
			if it.Created {
				createdCount++
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok_count":      okCount,
		"fail_count":    len(results) - okCount,
		"created_count": createdCount,
		"skipped_count": okCount - createdCount,
		"results":       results,
	})
}
