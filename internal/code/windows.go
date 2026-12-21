package code

import "strings"

// 引擎模型上下文窗口能力（qodercli 1.1.71 initialize 目录实测，2026-12-22）：
//
//   - availableContextWindows 决定 --context-window 可接受的档位；传不在列表里的
//     值会被静默忽略并回退到模型默认窗口（实测 300000 对 dfmodel 无效）。
//   - 不传 --context-window 时的生效窗口 = 目录里的 maxInputTokens（实测反推：
//     dfmodel 为 1M、mmodel_latest 为 180K、Auto 为 200K）。目录的
//     defaultContextWindow（全部 200000）只是 UI 默认标签，不参与 CLI 行为。
//   - 全部模型的 maxOutputTokens = 32000。
//   - efficient 是唯一只有 [200000] 档位的模型：传 400000/1000000 会被忽略并
//     回退 200000。
//
// 生产默认把 --context-window 设成 1000000（全部拉满）：除 efficient 外所有模型
// 生效窗口都是 1M；usage 估算用 EffectiveContextWindow 还原 context_usage_ratio 的分母。
const (
	// DefaultContextWindow 是生产默认的 --context-window 取值（全部拉满到 1M）。
	DefaultContextWindow = 1_000_000
	// DefaultMaxOutputTokens 是生产默认的单轮输出上限（引擎目录 maxOutputTokens）。
	// 经 --settings 的 model.preferences.<alias>.maxTokens 下发（引擎 1.1.71 的
	// --max-output-tokens flag 实测是 no-op，不用）。
	DefaultMaxOutputTokens = 32_000
)

// windowSpec 描述单个引擎别名可接受的窗口档位与不传 flag 时的生效窗口。
type windowSpec struct {
	allowed       []int // --context-window 可接受的值
	defaultWindow int   // 不传 --context-window 时的生效窗口（= maxInputTokens）
}

var (
	windowsAll = []int{200_000, 400_000, 1_000_000}

	// modelWindows 只登记受限模型；未登记的别名视为可用 [200K,400K,1M] 且默认 1M。
	modelWindows = map[string]windowSpec{
		// maxInputTokens = 200000
		"auto":      {allowed: windowsAll, defaultWindow: 200_000},
		"fast":      {allowed: windowsAll, defaultWindow: 200_000},
		"efficient": {allowed: []int{200_000}, defaultWindow: 200_000},
		// maxInputTokens = 180000
		"gmodel":        {allowed: windowsAll, defaultWindow: 180_000},
		"gmodel_latest": {allowed: windowsAll, defaultWindow: 180_000},
		"qmodel_38max":  {allowed: windowsAll, defaultWindow: 180_000},
		"qmodel_38o":    {allowed: windowsAll, defaultWindow: 180_000},
		"qfmodel":       {allowed: windowsAll, defaultWindow: 180_000},
		"kmodel_latest": {allowed: windowsAll, defaultWindow: 180_000},
		"mmodel_latest": {allowed: windowsAll, defaultWindow: 180_000},
		"mmodel":        {allowed: windowsAll, defaultWindow: 180_000},
		"smodel":        {allowed: windowsAll, defaultWindow: 180_000},
		"cmodel":        {allowed: windowsAll, defaultWindow: 180_000},
		// maxInputTokens 未上报（目录为 0，ratio 实测恒为 0），按默认 1M 处理
		"kmodel": {allowed: windowsAll, defaultWindow: 1_000_000},
		// maxInputTokens = 1000000（未登记的 1M 档走同一默认：windowsAll + 1M）
	}

	knownWindows = map[int]bool{200_000: true, 400_000: true, 1_000_000: true}
)

// EffectiveContextWindow 返回别名对应模型在 configured（--context-window 取值，
// <=0 表示不传 flag）下的实际生效窗口（token 数），即引擎 context_usage_ratio 的分母。
func EffectiveContextWindow(alias string, configured int) int {
	spec, ok := modelWindows[strings.ToLower(strings.TrimSpace(alias))]
	if !ok {
		// 未知模型（1M 档模型 / 引擎后续新增 / 自定义）：档位全开，默认 1M。
		if knownWindows[configured] {
			return configured
		}
		return 1_000_000
	}
	if configured > 0 {
		for _, w := range spec.allowed {
			if w == configured {
				return configured
			}
		}
	}
	return spec.defaultWindow
}
