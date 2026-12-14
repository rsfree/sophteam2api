package codepool

import "github.com/rsfree/sophteam2api/internal/sat"

// satZeroTpl 测试用的空 sat.Config 模板（不落盘、不发网络请求）。
func satZeroTpl() sat.Config {
	return sat.Config{APIBase: "http://127.0.0.1:1", RelayBase: "http://127.0.0.1:1"}
}
