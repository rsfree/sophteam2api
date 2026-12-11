package pool

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func testKey() []byte { return bytes.Repeat([]byte{0x2a}, stateKeySize) }

func TestParseStateKey(t *testing.T) {
	key := testKey()
	b64 := base64.StdEncoding.EncodeToString(key)
	if got, err := ParseStateKey(b64); err != nil || !bytes.Equal(got, key) {
		t.Fatalf("base64 解析失败: %v", err)
	}
	if got, err := ParseStateKey(hex.EncodeToString(key)); err != nil || !bytes.Equal(got, key) {
		t.Fatalf("hex 解析失败: %v", err)
	}
	for _, bad := range []string{"", "short", base64.StdEncoding.EncodeToString([]byte("12345"))} {
		if _, err := ParseStateKey(bad); err == nil {
			t.Fatalf("非法密钥 %q 应报错", bad)
		}
	}
}

func TestSealOpen(t *testing.T) {
	key := testKey()
	sealed, err := Seal(key, "stkp-secret")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains([]byte(sealed), []byte("stkp-secret")) {
		t.Fatal("密文里不应出现明文")
	}
	plain, err := Open(key, sealed)
	if err != nil || plain != "stkp-secret" {
		t.Fatalf("解密失败: %q %v", plain, err)
	}
	if _, err := Open(bytes.Repeat([]byte{9}, stateKeySize), sealed); err == nil {
		t.Fatal("换成别的密钥必须解密失败")
	}
	// 密文被篡改必须报错，而不是返回垃圾明文。
	raw, _ := base64.StdEncoding.DecodeString(sealed)
	raw[len(raw)-1] ^= 0xff
	if _, err := Open(key, base64.StdEncoding.EncodeToString(raw)); err == nil {
		t.Fatal("篡改密文必须解密失败")
	}
}

func TestSaveEncryptsAndReloads(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pool.json")
	const secret = "stkp-plaintext-should-never-hit-disk"

	cfg := DefaultConfig()
	cfg.StateKey = testKey()
	p := New(cfg, path)
	if _, err := p.Add(secret, "acct", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := p.Save(true); err != nil {
		t.Fatal(err)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte(secret)) {
		t.Fatal("落盘文件里仍有明文密钥")
	}
	if !bytes.Contains(raw, []byte(`"api_key_enc"`)) {
		t.Fatal("应写入 api_key_enc 字段")
	}

	// 重启：同一把密钥可以解回来。
	p2 := New(cfg, path)
	if err := p2.Load(); err != nil {
		t.Fatalf("重新加载失败: %v", err)
	}
	acc := p2.Get(IDFor(secret))
	if acc == nil || acc.APIKey != secret {
		t.Fatalf("密钥未能还原: %+v", acc)
	}

	// 缺密钥：必须明确报错，不能静默启动成空池（空池的一次 Save 会覆盖密文文件）。
	p3 := New(DefaultConfig(), path)
	err = p3.Load()
	if !errors.Is(err, ErrStateKeyMissing) {
		t.Fatalf("期望 ErrStateKeyMissing，实际 %v", err)
	}
}

func TestSaveMigratesPlaintext(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pool.json")
	const secret = "stkp-legacy-plaintext"

	// 旧版本写出的明文文件。
	legacy := New(DefaultConfig(), path)
	if _, err := legacy.Add(secret, "acct", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := legacy.Save(true); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(path); !bytes.Contains(raw, []byte(secret)) {
		t.Fatal("前置条件不成立：明文文件应含密钥")
	}

	// 配上密钥启动：读得回、且标记为待迁移。
	cfg := DefaultConfig()
	cfg.StateKey = testKey()
	migrated := New(cfg, path)
	if err := migrated.Load(); err != nil {
		t.Fatalf("兼容读明文失败: %v", err)
	}
	if acc := migrated.Get(IDFor(secret)); acc == nil || acc.APIKey != secret {
		t.Fatal("明文账号应能正常加载")
	}
	if !migrated.dirty {
		t.Fatal("配置密钥后应标记为待重写")
	}
	if err := migrated.Save(false); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(path); bytes.Contains(raw, []byte(secret)) {
		t.Fatal("迁移后不应再有明文密钥")
	}
}
