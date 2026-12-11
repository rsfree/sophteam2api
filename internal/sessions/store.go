// Package sessions 维护多份 Web 会话凭证（token + refresh token），
// 提供导入、探活、刷新与增长域（growth）读取。
//
// 与 internal/welfare 的边界：
//   - welfare 持有**唯一**一份「主会话」，并负责自动续期（refresh token 一次性轮换）；
//   - 本包存放额外导入的会话，刷新只能由本包手动触发，且必须排除主会话，
//     否则两边各自续期会互相把对方的 refresh token 作废。
package sessions

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// State 探活四态。blocked 与 invalid 必须分开：前者只退避，后者才摘号。
type State string

const (
	StateUnknown State = "unknown"
	StateValid   State = "valid"
	StateInvalid State = "invalid"
	StateBlocked State = "blocked"
	StateError   State = "error"
)

// Session 一份会话凭证及其元数据。Token / Refresh 只在本地落盘，禁止吐给前端。
type Session struct {
	ID          string    `json:"id"`
	Token       string    `json:"token"`
	Refresh     string    `json:"refresh,omitempty"`
	Note        string    `json:"note,omitempty"`
	UserID      string    `json:"user_id,omitempty"`
	DisplayName string    `json:"display_name,omitempty"`
	OrgID       string    `json:"org_id,omitempty"`
	InviteCode  string    `json:"invite_code,omitempty"`
	ExpiresAt   time.Time `json:"expires_at,omitzero"`
	State       State     `json:"state"`
	Reason      string    `json:"reason,omitempty"`
	ProbedAt    time.Time `json:"probed_at,omitzero"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// View 面向前端的脱敏视图。
type View struct {
	ID          string    `json:"id"`
	Note        string    `json:"note,omitempty"`
	UserID      string    `json:"user_id,omitempty"`
	DisplayName string    `json:"display_name,omitempty"`
	OrgID       string    `json:"org_id,omitempty"`
	InviteCode  string    `json:"invite_code,omitempty"`
	TokenTail   string    `json:"token_tail"`
	HasRefresh  bool      `json:"has_refresh"`
	ExpiresAt   time.Time `json:"expires_at,omitzero"`
	Expired     bool      `json:"expired"`
	State       State     `json:"state"`
	Reason      string    `json:"reason,omitempty"`
	ProbedAt    time.Time `json:"probed_at,omitzero"`
	CreatedAt   time.Time `json:"created_at"`
}

// Store 会话集合，落盘为单个 JSON 文件。并发安全。
type Store struct {
	mu    sync.RWMutex
	path  string
	items map[string]*Session
	now   func() time.Time
}

// New 构造存储；path 为空则只在内存中保存。
func New(path string) *Store {
	return &Store{path: path, items: map[string]*Session{}, now: time.Now}
}

// Load 从磁盘恢复。文件不存在视为空集合。
func (s *Store) Load() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.path == "" {
		return nil
	}
	raw, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var doc struct {
		Items []*Session `json:"items"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("sessions: 解析 %s 失败: %w", s.path, err)
	}
	for _, it := range doc.Items {
		if it == nil || strings.TrimSpace(it.Token) == "" {
			continue
		}
		if it.ID == "" {
			it.ID = fingerprint(it.Token)
		}
		if it.State == "" {
			it.State = StateUnknown
		}
		s.items[it.ID] = it
	}
	return nil
}

// Save 原子落盘（临时文件 + rename，权限 0600）。
func (s *Store) Save() error {
	s.mu.RLock()
	doc := struct {
		Version int        `json:"version"`
		SavedAt time.Time  `json:"saved_at"`
		Items   []*Session `json:"items"`
	}{Version: 1, SavedAt: s.now(), Items: s.snapshotLocked()}
	s.mu.RUnlock()
	if s.path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	buf, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, append(buf, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

func (s *Store) snapshotLocked() []*Session {
	out := make([]*Session, 0, len(s.items))
	for _, it := range s.items {
		cp := *it
		out = append(out, &cp)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out
}

// List 返回脱敏视图与汇总。
func (s *Store) List() ([]View, map[string]int) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	now := s.now()
	views := make([]View, 0, len(s.items))
	stats := map[string]int{"total": 0, "valid": 0, "invalid": 0, "blocked": 0, "unknown": 0, "expired": 0}
	for _, it := range s.snapshotLocked() {
		v := View{
			ID: it.ID, Note: it.Note, UserID: it.UserID, DisplayName: it.DisplayName,
			OrgID: it.OrgID, InviteCode: it.InviteCode, TokenTail: tail(it.Token, 4),
			HasRefresh: it.Refresh != "", ExpiresAt: it.ExpiresAt,
			Expired: !it.ExpiresAt.IsZero() && it.ExpiresAt.Before(now),
			State:   it.State, Reason: it.Reason, ProbedAt: it.ProbedAt, CreatedAt: it.CreatedAt,
		}
		views = append(views, v)
		stats["total"]++
		switch it.State {
		case StateValid:
			stats["valid"]++
		case StateInvalid:
			stats["invalid"]++
		case StateBlocked:
			stats["blocked"]++
		default:
			stats["unknown"]++
		}
		if v.Expired {
			stats["expired"]++
		}
	}
	return views, stats
}

// Get 返回副本，避免调用方在锁外改到内部状态。
func (s *Store) Get(id string) (Session, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	it, ok := s.items[id]
	if !ok {
		return Session{}, false
	}
	return *it, true
}

// Tokens 取指定会话的 token 与 refresh。
func (s *Store) Tokens(id string) (token, refresh string, ok bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	it, found := s.items[id]
	if !found {
		return "", "", false
	}
	return it.Token, it.Refresh, true
}

// Import 导入一份会话。text 支持三种形态：
//
//	{"token":"…","refreshToken":"…"}   localStorage 里的整段 JSON
//	token=…; refreshToken=…            k=v 形式
//	eyJhbGciOi…                        裸 token
//
// created=false 表示该 token 已存在（按指纹去重，不产生任何上游调用）。
func (s *Store) Import(text, note string) (Session, bool, error) {
	fields, err := ParseCredential(text)
	if err != nil {
		return Session{}, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	id := fingerprint(fields.Token)
	now := s.now()
	if it, exists := s.items[id]; exists {
		if fields.Refresh != "" && fields.Refresh != it.Refresh {
			it.Refresh = fields.Refresh
		}
		if note != "" {
			it.Note = note
		}
		it.UpdatedAt = now
		return *it, false, nil
	}
	it := &Session{
		ID: id, Token: fields.Token, Refresh: fields.Refresh, Note: note,
		State: StateUnknown, CreatedAt: now, UpdatedAt: now,
	}
	if t, ok := JWTExpiry(fields.Token); ok {
		it.ExpiresAt = t
	}
	s.items[id] = it
	return *it, true, nil
}

// Credential 解析后的凭据字段。
type Credential struct {
	Token   string
	Refresh string
}

// ParseCredential 兼容 JSON / k=v / 裸值三种粘贴形态。
func ParseCredential(text string) (Credential, error) {
	text = strings.TrimSpace(strings.Trim(strings.TrimSpace(text), `"'`))
	if text == "" {
		return Credential{}, errors.New("sessions: 凭据为空")
	}
	if strings.HasPrefix(text, "{") {
		var doc map[string]any
		if err := json.Unmarshal([]byte(text), &doc); err != nil {
			return Credential{}, fmt.Errorf("sessions: JSON 解析失败: %w", err)
		}
		pick := func(keys ...string) string {
			for _, k := range keys {
				if v, ok := doc[k]; ok {
					if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
						return strings.TrimSpace(s)
					}
				}
			}
			return ""
		}
		// localStorage 的键是 {token, refreshToken}；也兼容 snake_case 与 access_token。
		c := Credential{
			Token:   pick("token", "access_token", "accessToken"),
			Refresh: pick("refreshToken", "refresh_token"),
		}
		if c.Token == "" {
			return Credential{}, errors.New("sessions: JSON 里没有 token 字段")
		}
		return c, nil
	}
	if strings.Contains(text, "=") {
		var c Credential
		for _, chunk := range strings.FieldsFunc(text, func(r rune) bool {
			return r == ';' || r == '&' || r == '\n'
		}) {
			k, v, ok := strings.Cut(chunk, "=")
			if !ok {
				continue
			}
			k = strings.ToLower(strings.TrimSpace(k))
			v = strings.Trim(strings.TrimSpace(v), `"'`)
			switch k {
			case "token", "access_token", "accesstoken":
				c.Token = v
			case "refreshtoken", "refresh_token":
				c.Refresh = v
			}
		}
		if c.Token == "" {
			return Credential{}, errors.New("sessions: 没有解析到 token")
		}
		return c, nil
	}
	return Credential{Token: text}, nil
}

// Remove 删除会话（仅本地；上游没有吊销接口）。
func (s *Store) Remove(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.items[id]; !ok {
		return false
	}
	delete(s.items, id)
	return true
}

// MarkProbes 批量写回探活结果。
func (s *Store) MarkProbes(results map[string]ProbeResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for id, r := range results {
		it, ok := s.items[id]
		if !ok {
			continue
		}
		it.State = r.State
		it.Reason = r.Reason
		it.ProbedAt = now
		it.UpdatedAt = now
		if r.State == StateValid {
			if r.UserID != "" {
				it.UserID = r.UserID
			}
			if r.DisplayName != "" {
				it.DisplayName = r.DisplayName
			}
			if r.OrgID != "" {
				it.OrgID = r.OrgID
			}
			if !r.ExpiresAt.IsZero() {
				it.ExpiresAt = r.ExpiresAt
			}
		}
	}
}

// Rotate 写回刷新后的凭证（refresh token 一次性轮换，必须原子落盘）。
func (s *Store) Rotate(id, token, refresh string, exp time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	it, ok := s.items[id]
	if !ok {
		return
	}
	now := s.now()
	it.Token = token
	if refresh != "" {
		it.Refresh = refresh
	}
	if !exp.IsZero() {
		it.ExpiresAt = exp
	} else if t, ok := JWTExpiry(token); ok {
		it.ExpiresAt = t
	}
	it.State = StateValid
	it.Reason = ""
	it.ProbedAt = now
	it.UpdatedAt = now
}

// SetRefresh 单独补写 refresh token（导入时结构化字段里带了就用它）。
func (s *Store) SetRefresh(id, refresh string) {
	if strings.TrimSpace(refresh) == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	it, ok := s.items[id]
	if !ok {
		return
	}
	it.Refresh = strings.TrimSpace(refresh)
	it.UpdatedAt = s.now()
}

// SetGrowth 缓存增长域快照里的邀请码，供列表展示。
func (s *Store) SetGrowth(id, inviteCode string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	it, ok := s.items[id]
	if !ok || inviteCode == "" {
		return
	}
	it.InviteCode = inviteCode
	it.UpdatedAt = s.now()
}

func fingerprint(token string) string {
	sum := sha256.Sum256([]byte(token))
	return fmt.Sprintf("%x", sum[:6])
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

// JWTExpiry 从 JWT payload 里取 exp（不校验签名，只用于展示到期时间）。
func JWTExpiry(token string) (time.Time, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return time.Time{}, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return time.Time{}, false
	}
	var doc struct {
		Exp int64 `json:"exp"`
	}
	if err := json.Unmarshal(payload, &doc); err != nil || doc.Exp <= 0 {
		return time.Time{}, false
	}
	return time.Unix(doc.Exp, 0), true
}

// ImportBatchResult 批量导入的单条结果。
type ImportBatchResult struct {
	Line    int    `json:"line"`
	OK      bool   `json:"ok"`
	Created bool   `json:"created"`
	ID      string `json:"id,omitempty"`
	State   State  `json:"state,omitempty"`
	Error   string `json:"error,omitempty"`
}

// ImportBatch 按行批量导入，逐条返回结果。
//
// 刻意不整批回滚：一批里有一两个坏行是常态，整批失败会逼用户重新粘贴全部，
// 也让「哪一行坏了」无从判断。空行与 # 开头的注释行跳过。
// 与 Import 一样按 token 指纹幂等，重复导入不产生上游调用。
func (s *Store) ImportBatch(text, note string) []ImportBatchResult {
	out := make([]ImportBatchResult, 0, 8)
	for i, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		item, created, err := s.Import(line, note)
		r := ImportBatchResult{Line: i + 1, OK: err == nil, Created: created}
		if err != nil {
			r.Error = err.Error()
		} else {
			r.ID, r.State = item.ID, item.State
		}
		out = append(out, r)
	}
	return out
}
