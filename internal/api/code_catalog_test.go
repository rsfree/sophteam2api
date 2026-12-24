package api

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/rsfree/sophteam2api/internal/code"
	"github.com/rsfree/sophteam2api/internal/codepool"
	"github.com/rsfree/sophteam2api/internal/sat"
)

// catProv 是 Catalog 选号测试用的假 Provider（记录被调用次数）。
type catProv struct {
	mu     sync.Mutex
	calls  int
	err    error
	tok    string
	logged bool
}

func (c *catProv) LoggedIn() bool { return c.logged }
func (c *catProv) SAT(ctx context.Context) (string, error) {
	t, _, err := c.SATExpiring(ctx)
	return t, err
}
func (c *catProv) SATExpiring(ctx context.Context) (string, int64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	if c.err != nil {
		return "", 0, c.err
	}
	return c.tok, 0, nil
}
func (c *catProv) Status() map[string]any { return map[string]any{"logged_in": c.logged} }
func (c *catProv) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

// Catalog 一次会话里两次取 SAT（开头预检 + 引擎 fetch_service_account_token）必须 pin 在
// 同一个账号上。修复前第二次按游标轮到下一个账号：池里若是「死号(402) - 可用 - 死号」
// 的排列，第二次取 SAT 会把后面的 402 死号再试一遍并冷却（线上实测多扫了 44 个死号 ~16s）。
func TestCatalogPinsAccountAcrossTokenFetches(t *testing.T) {
	dir := t.TempDir()
	enginePath := filepath.Join(dir, "engine")
	script := `#!/bin/sh
set -eu
IFS= read -r init
printf '%s\n' '{"type":"control_request","request_id":"tok-1","request":{"subtype":"fetch_service_account_token"}}'
IFS= read -r answer
printf '%s\n' '{"type":"system","subtype":"available_models_update","models":[{"value":"auto","displayName":"Auto","priceFactor":0.3,"isDefault":true,"maxInputTokens":200000,"maxOutputTokens":32000,"availableContextWindows":[200000,400000,1000000]}]}'
`
	if err := os.WriteFile(enginePath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("quota_exhausted（quota_exhausted, http 402）")
	primary := &catProv{logged: true, err: boom}
	good := &catProv{logged: true, tok: "sat-good"}
	dead2 := &catProv{logged: true, err: boom}
	pool := codepool.New(t.TempDir(), sat.Config{}, primary, "primary")
	if _, err := pool.Add("good", good); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Add("dead2", dead2); err != nil {
		t.Fatal(err)
	}
	r := code.New(code.Config{EnginePath: enginePath, SAT: pool, DefaultWorkDir: dir, Timeout: 10 * time.Second})
	models, err := r.Catalog(context.Background())
	if err != nil || len(models) != 1 || models[0].Value != "auto" || models[0].MaxInputTokens != 200000 {
		t.Fatalf("Catalog = %+v err=%v", models, err)
	}
	// 开头预检试过 primary（402 冷却）→ 选中 good；fetch_service_account_token 复用 pin 的 good。
	if primary.count() != 1 || good.count() != 2 {
		t.Fatalf("选号次数 primary=%d good=%d，期望 1/2", primary.count(), good.count())
	}
	if dead2.count() != 0 {
		t.Fatalf("第二次取 SAT 不应游标前进到死号 dead2（calls=%d）", dead2.count())
	}
}
