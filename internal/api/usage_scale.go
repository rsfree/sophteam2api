package api

import "github.com/rsfree/sophteam2api/internal/code"

// usageWindow 返回该引擎别名在当前 Runner 配置下 context_usage_ratio 的分母
// （= 引擎生效的上下文窗口 token 数）。
//
// 实测（qodercli 1.1.71）：context_usage_ratio = input_tokens / 生效窗口。
// 生效窗口由 --context-window 决定；引擎只接受模型可用档位，不匹配时回退模型
// 默认窗口。具体映射见 internal/code/windows.go 的 EffectiveContextWindow。
// 未装配 Runner（单测等）时按生产默认（全部拉满 1M）计算。
func (s *Server) usageWindow(alias string) float64 {
	configured := code.DefaultContextWindow
	if s != nil && s.Code != nil {
		configured = s.Code.ContextWindow()
	}
	return float64(code.EffectiveContextWindow(alias, configured))
}
