package pool

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// 状态文件与密钥不匹配属于「继续跑就会毁数据」的错误，调用方必须拒绝启动：
// 空池启动后的一次 Save 就会把密文文件覆盖成空文件，账号不可恢复。
var (
	ErrStateKeyMissing = errors.New("状态文件已加密，但未配置 SOPHTEAM_STATE_KEY")
	ErrStateDecrypt    = errors.New("状态文件解密失败（密钥不匹配或密文损坏）")
)

// stateKeySize 是 AES-256 的密钥长度。
const stateKeySize = 32

// ParseStateKey 解析 SOPHTEAM_STATE_KEY：接受 base64 或 hex 编码的 32 字节。
//
// 只接受固定长度：拒绝让运维「随手写个口令」当密钥，否则等价于没有加密。
func ParseStateKey(raw string) ([]byte, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, fmt.Errorf("密钥为空")
	}
	if b, err := base64.StdEncoding.DecodeString(raw); err == nil && len(b) == stateKeySize {
		return b, nil
	}
	if b, err := base64.RawURLEncoding.DecodeString(raw); err == nil && len(b) == stateKeySize {
		return b, nil
	}
	if b, err := hex.DecodeString(raw); err == nil && len(b) == stateKeySize {
		return b, nil
	}
	return nil, fmt.Errorf("需要 32 字节（base64 或 hex），实际长度不符")
}

// Seal 用 AES-256-GCM 加密，输出 base64(nonce||ciphertext)。
// 每次加密使用新 nonce，同一明文两次加密结果不同。
func Seal(key []byte, plain string) (string, error) {
	aead, err := newAEAD(key)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	out := aead.Seal(nonce, nonce, []byte(plain), nil)
	return base64.StdEncoding.EncodeToString(out), nil
}

// Open 解密 Seal 的产物。密文被截断、密钥不对都会返回错误（GCM 自带完整性校验）。
func Open(key []byte, sealed string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(sealed))
	if err != nil {
		return "", fmt.Errorf("密文不是合法 base64: %w", err)
	}
	aead, err := newAEAD(key)
	if err != nil {
		return "", err
	}
	if len(raw) < aead.NonceSize() {
		return "", fmt.Errorf("密文长度不足")
	}
	nonce, body := raw[:aead.NonceSize()], raw[aead.NonceSize():]
	plain, err := aead.Open(nil, nonce, body, nil)
	if err != nil {
		return "", fmt.Errorf("解密失败（密钥不匹配或密文损坏）")
	}
	return string(plain), nil
}

func newAEAD(key []byte) (cipher.AEAD, error) {
	if len(key) != stateKeySize {
		return nil, fmt.Errorf("密钥长度必须是 %d 字节", stateKeySize)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}
