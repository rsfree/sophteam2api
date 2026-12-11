package pool

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rsfree/sophteam2api/internal/upstream"
)

// stateFile 落盘格式。配置了 StateKey 时 api_key 以密文（api_key_enc）存储；
// 否则沿用旧的明文 api_key，权限 0600。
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
	needsRewrite := false
	for _, a := range st.Accounts {
		if a == nil {
			continue
		}
		switch {
		case a.APIKeyEnc != "":
			// 密文优先：配置缺 key 时不能静默当成空池，否则会把号池「正常启动成空」。
			if len(p.cfg.StateKey) == 0 {
				return fmt.Errorf("%w: %s", ErrStateKeyMissing, p.statePath)
			}
			plain, err := Open(p.cfg.StateKey, a.APIKeyEnc)
			if err != nil {
				return fmt.Errorf("%w: 账号 %s: %v", ErrStateDecrypt, a.ID, err)
			}
			a.APIKey = plain
			a.APIKeyEnc = ""
		case a.APIKey != "" && len(p.cfg.StateKey) > 0:
			// 旧的明文文件：本次启动后重写为密文。
			needsRewrite = true
		}
		if a.APIKey == "" {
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
	p.dirty = needsRewrite // 明文→密文的迁移在下次 Save 完成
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
		// 复制一份再序列化：加密只影响落盘，不能污染内存里的明文密钥。
		a := *p.byID[id]
		st.Accounts = append(st.Accounts, &a)
	}
	p.dirty = false
	p.mu.Unlock()

	if len(p.cfg.StateKey) > 0 {
		for _, a := range st.Accounts {
			enc, err := Seal(p.cfg.StateKey, a.APIKey)
			if err != nil {
				return err
			}
			a.APIKeyEnc = enc
			a.APIKey = ""
		}
	} else {
		for _, a := range st.Accounts {
			a.APIKeyEnc = ""
		}
	}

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
//
// 单条支持两种写法：
//
//	stkp-xxx                                 仅密钥，走全局上游
//	3ae_xxx@https://api.sophnet.com          密钥@基址，走该账号专属入口
func (p *Pool) BootstrapFromCSV(raw string) int {
	n := 0
	for _, item := range strings.Split(raw, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		key, base, hasBase := strings.Cut(item, "@")
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		if p.Get(IDFor(key)) != nil {
			continue // 已入池：保留运行时状态与人工配置的入口
		}
		a, err := p.Add(key, "", nil, nil, nil)
		if err != nil {
			continue
		}
		if hasBase {
			if b := strings.TrimSpace(base); b != "" {
				p.SetMeta(a.ID, upstream.Normalize(b), "")
			}
		}
		n++
	}
	if n > 0 {
		p.mu.Lock()
		p.dirty = true
		p.mu.Unlock()
	}
	return n
}
