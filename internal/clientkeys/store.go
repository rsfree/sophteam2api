// Package clientkeys 管理「下游调用密钥」（全局 key）。
//
// 与号池的分工：号池里的是**上游凭证**（stkp- / 3ae_ / 服务密钥），只有网关自己用；
// 这里存的是发给调用方的**下游钥匙**，一个 key 用整池，池的轮换对调用方透明。
//
// 存储纪律：
//   - 只存 sha256(token)，不存明文；明文只在创建时返回一次；
//   - 文件 0600，落在 data/ 下（容器里是 bind mount）；
//   - 使用计数在内存累加，最多每 30 秒落盘一次，避免每个请求都写盘。
package clientkeys

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Key 一把下游密钥（脱敏视图，不含明文）。
type Key struct {
	ID         string    `json:"id"`
	Name       string    `json:"name,omitempty"`
	Note       string    `json:"note,omitempty"`
	Hash       string    `json:"hash"`
	Tail       string    `json:"tail"`
	Enabled    bool      `json:"enabled"`
	CreatedAt  time.Time `json:"created_at"`
	LastUsedAt time.Time `json:"last_used_at,omitzero"`
	Requests   int64     `json:"requests"`
}

// Store 线程安全的下游密钥表。
type Store struct {
	mu       sync.Mutex
	path     string
	items    map[string]*Key // id -> key
	byHash   map[string]string
	order    []string
	dirty    bool
	lastSave time.Time
}

type fileDoc struct {
	Version int   `json:"version"`
	Keys    []Key `json:"keys"`
}

// New 构造；path 为空表示不落盘（测试用）。
func New(path string) *Store {
	return &Store{path: path, items: map[string]*Key{}, byHash: map[string]string{}}
}

// Load 读取磁盘状态；文件不存在视为空表。
func (s *Store) Load() error {
	if s.path == "" {
		return nil
	}
	buf, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	var doc fileDoc
	if err := json.Unmarshal(buf, &doc); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range doc.Keys {
		k := doc.Keys[i]
		if k.ID == "" || k.Hash == "" {
			continue
		}
		kk := k
		s.items[kk.ID] = &kk
		s.byHash[kk.Hash] = kk.ID
		s.order = append(s.order, kk.ID)
	}
	return nil
}

// Save 落盘（0600）。
func (s *Store) Save() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveLocked()
}

func (s *Store) saveLocked() error {
	if s.path == "" {
		s.dirty = false
		return nil
	}
	doc := fileDoc{Version: 1, Keys: make([]Key, 0, len(s.order))}
	for _, id := range s.order {
		if k := s.items[id]; k != nil {
			doc.Keys = append(doc.Keys, *k)
		}
	}
	buf, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o750); err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, append(buf, '\n'), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, s.path); err != nil {
		return err
	}
	s.dirty = false
	s.lastSave = time.Now()
	return nil
}

// Add 新建一把密钥，返回明文（只此一次）。
func (s *Store) Add(name, note string) (string, Key, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", Key{}, err
	}
	plain := "sk-" + hex.EncodeToString(buf)
	k := Key{
		ID:        newID(),
		Name:      strings.TrimSpace(name),
		Note:      strings.TrimSpace(note),
		Hash:      Hash(plain),
		Tail:      tail(plain, 4),
		Enabled:   true,
		CreatedAt: time.Now(),
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.items[k.ID] = &k
	s.byHash[k.Hash] = k.ID
	s.order = append(s.order, k.ID)
	_ = s.saveLocked()
	return plain, k, nil
}

// List 返回全部密钥（按创建顺序）。
func (s *Store) List() []Key {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Key, 0, len(s.order))
	for _, id := range s.order {
		if k := s.items[id]; k != nil {
			out = append(out, *k)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

// Update 改名称 / 备注 / 启停；返回是否找到。
func (s *Store) Update(id string, name, note *string, enabled *bool) (Key, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := s.items[id]
	if k == nil {
		return Key{}, false
	}
	if name != nil {
		k.Name = strings.TrimSpace(*name)
	}
	if note != nil {
		k.Note = strings.TrimSpace(*note)
	}
	if enabled != nil {
		k.Enabled = *enabled
	}
	_ = s.saveLocked()
	return *k, true
}

// Remove 吊销并删除。
func (s *Store) Remove(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := s.items[id]
	if k == nil {
		return false
	}
	delete(s.items, id)
	delete(s.byHash, k.Hash)
	for i, x := range s.order {
		if x == id {
			s.order = append(s.order[:i], s.order[i+1:]...)
			break
		}
	}
	_ = s.saveLocked()
	return true
}

// Verify 校验一把下游密钥；命中且启用时累加使用计数（最多 30 秒落盘一次）。
func (s *Store) Verify(token string) bool {
	token = strings.TrimSpace(token)
	if token == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	id, ok := s.byHash[Hash(token)]
	if !ok {
		return false
	}
	k := s.items[id]
	if k == nil || !k.Enabled {
		return false
	}
	k.Requests++
	k.LastUsedAt = time.Now()
	s.dirty = true
	if time.Since(s.lastSave) > 30*time.Second {
		_ = s.saveLocked()
	}
	return true
}

// Total 当前密钥总数（含禁用）。
func (s *Store) Total() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.items)
}

// Stats 概览。
func (s *Store) Stats() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	var enabled int
	var req int64
	for _, k := range s.items {
		if k.Enabled {
			enabled++
		}
		req += k.Requests
	}
	return map[string]any{"total": len(s.items), "enabled": enabled, "requests": req}
}

// Hash 计算密钥指纹（sha256 hex）。
func Hash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func newID() string {
	buf := make([]byte, 6)
	if _, err := rand.Read(buf); err != nil {
		return hex.EncodeToString([]byte(time.Now().Format("150405.000")))
	}
	return hex.EncodeToString(buf)
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}
