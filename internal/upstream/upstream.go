// Package upstream 统一上游基址解析。
//
// SophNet 的推理网关有多个门牌，实测是同一条 envoy 链路、同一套协议：
//
//	https://api.sophnet.com/v1/*
//	https://www.sophnet.com/api/open-apis/v1/*
//
// 运维手里拿到的往往是「完整端点」（/v1/chat/completions）或带 /v1 的 SDK 基址，
// 反代内部只认基址，故统一在这里归一化，避免把 /v1/chat/completions 拼成两遍。
package upstream

import "strings"

const (
	// Default 控制台同域入口（历史默认，福利/平台接口同域）。
	Default = "https://www.sophnet.com/api/open-apis"
	// APIDomain 官方 API 入口根域，路径与 Default 等价。
	APIDomain = "https://api.sophnet.com"
)

// suffixes 需要剥离的端点后缀；长串在前，避免先剥 /v1 剩下 /chat/completions。
var suffixes = []string{
	"/v1/chat/completions",
	"/v1/messages",
	"/v1/responses",
	"/v1/embeddings",
	"/v1/models",
	"/chat/completions",
	"/messages",
	"/responses",
	"/embeddings",
	"/models",
	"/anthropic",
	"/v1",
}

// Normalize 接受基址、/v1 前缀或完整端点，返回可直接拼接 /v1/... 的基址。
func Normalize(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return Default
	}
	s = strings.TrimRight(s, "/")
	for _, suf := range suffixes {
		if strings.HasSuffix(s, suf) {
			s = strings.TrimRight(strings.TrimSuffix(s, suf), "/")
			break
		}
	}
	if s == "" {
		return Default
	}
	if !strings.HasPrefix(s, "http://") && !strings.HasPrefix(s, "https://") {
		s = "https://" + s
	}
	return s
}

// Same 判断两个基址是否指向同一入口（归一化后比较）。
func Same(a, b string) bool {
	return Normalize(a) == Normalize(b)
}
