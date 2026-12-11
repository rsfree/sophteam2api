package pool

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// stateFile 落盘格式。密钥明文存储于本地文件，权限 0600。
type stateFile struct {
	Version  int        `json:"version"`
	SavedAt  time.Time  `json:"saved_at"`
	Strategy string     `json:"strategy"`
	Accounts []*Account `json:"accounts"`
}

// Load 读取状态文件；不存在或损坏时保持空池并返回错误（调用方可忽略）。
func (p *Pool) Load() error {
	if p.statePath == "" {
		return nil
	}
	data, err := os.ReadFile(p.statePath)
	if err != nil {
		return err
	}
	var st stateFile
	if err := json.Unmarshal(data, &st); err != nil {
		return err
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	for _, a := range st.Accounts {
		if a == nil || a.APIKey == "" {
			continue
		}
		if a.ID == "" {
			a.ID = IDFor(a.APIKey)
		}
		if a.MaxInFlight == 0 {
			a.MaxInFlight = p.cfg.DefaultMaxInFlight
		}
		if a.WeightScale <= 0 {
			a.WeightScale = 1
		}
		if a.ModelBlocked == nil {
			a.ModelBlocked = map[string]time.Time{}
		}
		if a.ModelOK == nil {
			a.ModelOK = map[string]time.Time{}
		}
		a.InFlight = 0 // 重启后没有真实在途
		p.byID[a.ID] = a
		p.order = append(p.order, a.ID)
	}
	switch st.Strategy {
	case WeightedRandom, RoundRobin, SequentialExhaust:
		p.cfg.Strategy = st.Strategy
	}
	p.dirty = false
	return nil
}

// Save 原子落盘（写临时文件后 rename）。force 为真时忽略 dirty 标记。
func (p *Pool) Save(force bool) error {
	if p.statePath == "" {
		return nil
	}
	p.mu.Lock()
	if !p.dirty && !force {
		p.mu.Unlock()
		return nil
	}
	st := stateFile{
		Version:  1,
		SavedAt:  time.Now(),
		Strategy: p.cfg.Strategy,
		Accounts: make([]*Account, 0, len(p.order)),
	}
	for _, id := range p.order {
		st.Accounts = append(st.Accounts, p.byID[id])
	}
	p.dirty = false
	p.mu.Unlock()

	data, err := json.MarshalIndent(st, "", " ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(p.statePath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp := p.statePath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p.statePath)
}

// BootstrapFromCSV 从逗号分隔的密钥串初始化；已存在的账号不覆盖运行时状态。
func (p *Pool) BootstrapFromCSV(raw string) int {
	n := 0
	for _, k := range strings.Split(raw, ",") {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		if _, err := p.Add(k, "", nil, nil, nil); err == nil {
			n++
		}
	}
	if n > 0 {
		p.mu.Lock()
		p.dirty = true
		p.mu.Unlock()
	}
	return n
}
