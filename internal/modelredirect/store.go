// Package modelredirect 管理 /code/v1 的模型重定向规则（客户端模型名 → 引擎目录里的模型名）。
//
// 面板「模型重定向」保存、JSON 落盘（0600），每次保存后下一次请求立即生效：
//   - 客户端在 /code/v1/chat/completions 里用 From 调用，网关改写成 To 再去匹配引擎目录；
//   - To 必须是引擎目录（/code/v1/models）里的模型名或别名（保存时校验，单跳，不允许链式）；
//   - From 会作为虚拟模型条目出现在 /code/v1/models，供客户端发现。
package modelredirect

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const (
	// MaxRules 单次保存允许的最大规则条数：防止误粘贴把面板与 /v1/models 撑爆。
	MaxRules = 500
	// maxNameLen 单条模型名的长度上限。
	maxNameLen = 200
)

// Rule 一条重定向：客户端调用 From，上游实际收到 To。
type Rule struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// Store 线程安全的重定向表；path 为空表示只驻留内存（测试用）。
type Store struct {
	mu    sync.RWMutex
	path  string
	rules []Rule
	index map[string]string
}

type fileDoc struct {
	Version   int    `json:"version"`
	Redirects []Rule `json:"redirects"`
}

// New 构造 Store；path 为空表示不落盘。
func New(path string) *Store {
	return &Store{path: path, index: map[string]string{}}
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
		return fmt.Errorf("解析重定向文件失败: %w", err)
	}
	rules, err := Normalize(doc.Redirects)
	if err != nil {
		return fmt.Errorf("重定向文件内容无效: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setLocked(rules)
	return nil
}

// Normalize 去空白、过滤整行空白并校验，返回可落盘的规则切片。
//
// 约束（与单跳改写语义一致）：
//   - 左右两边都必填，且不能含空白字符；
//   - 左边不能重复；左右不能相同（无需重定向）；
//   - 右边不能再是另一条规则的左边（链式/环状会绕过单跳改写，必须直接填最终上游 id）。
func Normalize(rules []Rule) ([]Rule, error) {
	out := make([]Rule, 0, len(rules))
	seen := make(map[string]int, len(rules))
	for i, r := range rules {
		from := strings.TrimSpace(r.From)
		to := strings.TrimSpace(r.To)
		if from == "" && to == "" {
			// 整行空白：视为 UI 里没填的占位行，直接忽略。
			continue
		}
		if from == "" || to == "" {
			return nil, fmt.Errorf("第 %d 行：左边和右边都必须填写", i+1)
		}
		if len(from) > maxNameLen || len(to) > maxNameLen {
			return nil, fmt.Errorf("第 %d 行：模型名超过 %d 字符", i+1, maxNameLen)
		}
		if strings.ContainsAny(from, " \t\r\n") || strings.ContainsAny(to, " \t\r\n") {
			return nil, fmt.Errorf("第 %d 行：模型名不能包含空白字符", i+1)
		}
		if from == to {
			return nil, fmt.Errorf("第 %d 行：左边与右边相同（%s），无需重定向", i+1, from)
		}
		if prev, dup := seen[from]; dup {
			return nil, fmt.Errorf("第 %d 行与第 %d 行左边重复：%s", i+1, prev, from)
		}
		seen[from] = i + 1
		out = append(out, Rule{From: from, To: to})
	}
	if len(out) > MaxRules {
		return nil, fmt.Errorf("重定向规则最多 %d 条（当前 %d 条）", MaxRules, len(out))
	}
	for i, r := range out {
		if prev, ok := seen[r.To]; ok {
			return nil, fmt.Errorf("第 %d 行：目标 %s 也是重定向名（第 %d 行），请直接填最终上游 id", i+1, r.To, prev)
		}
	}
	return out, nil
}

func (s *Store) setLocked(rules []Rule) {
	s.rules = append([]Rule(nil), rules...)
	idx := make(map[string]string, len(rules))
	for _, r := range rules {
		idx[r.From] = r.To
	}
	s.index = idx
}

// Replace 校验并整体替换规则；先落盘再换内存，写盘失败时旧规则保持生效。
func (s *Store) Replace(rules []Rule) ([]Rule, error) {
	clean, err := Normalize(rules)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.path != "" {
		doc := fileDoc{Version: 1, Redirects: clean}
		buf, err := json.MarshalIndent(doc, "", "  ")
		if err != nil {
			return nil, err
		}
		if err := os.MkdirAll(filepath.Dir(s.path), 0o750); err != nil {
			return nil, err
		}
		tmp := s.path + ".tmp"
		if err := os.WriteFile(tmp, append(buf, '\n'), 0o600); err != nil {
			return nil, err
		}
		if err := os.Rename(tmp, s.path); err != nil {
			return nil, err
		}
	}
	s.setLocked(clean)
	return append([]Rule(nil), clean...), nil
}

// Lookup 返回 from 对应的上游 id；未命中返回 ("", false)。
func (s *Store) Lookup(from string) (string, bool) {
	if s == nil {
		return "", false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	to, ok := s.index[from]
	return to, ok
}

// List 返回规则快照（按保存顺序）。
func (s *Store) List() []Rule {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Rule, len(s.rules))
	copy(out, s.rules)
	return out
}

// Len 返回当前规则条数。
func (s *Store) Len() int {
	if s == nil {
		return 0
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.rules)
}
