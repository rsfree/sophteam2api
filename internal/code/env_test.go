package code

import (
	"strings"
	"testing"
)

// engineEnv 必须强制注入 QODER_EXPOSE_TOKEN_USAGE=1（引擎默认把 usage 的 token 计数
// 清零，只有该开关打开才上报真实 input/output/cache_read），且要覆盖宿主环境里已有
// 的同名变量（不能出现两条）。
func TestEngineEnvExposesTokenUsage(t *testing.T) {
	env := engineEnv("/tmp/payload.json", []string{
		"PATH=/usr/bin",
		"QODER_EXPOSE_TOKEN_USAGE=0",
		"QODER_SDK_AUTH_PAYLOAD_FILE=/should/be/dropped",
		"QODER_SERVICE_ACCOUNT_KEY=secret",
	})
	var expose, payload []string
	sawPath := false
	for _, kv := range env {
		switch {
		case strings.HasPrefix(kv, "QODER_EXPOSE_TOKEN_USAGE="):
			expose = append(expose, kv)
		case strings.HasPrefix(kv, "QODER_SDK_AUTH_PAYLOAD_FILE="):
			payload = append(payload, kv)
		case strings.HasPrefix(kv, "QODER_SERVICE_ACCOUNT_KEY="):
			t.Fatalf("凭证变量未清掉: %s", kv)
		case kv == "PATH=/usr/bin":
			sawPath = true
		}
	}
	if len(expose) != 1 || expose[0] != "QODER_EXPOSE_TOKEN_USAGE=1" {
		t.Fatalf("QODER_EXPOSE_TOKEN_USAGE 应恰好一条且为 1，实际 %v", expose)
	}
	if len(payload) != 1 || payload[0] != "QODER_SDK_AUTH_PAYLOAD_FILE=/tmp/payload.json" {
		t.Fatalf("载荷变量应被替换为唯一一条，实际 %v", payload)
	}
	if !sawPath {
		t.Fatalf("宿主普通变量应保留: %v", env)
	}
}
