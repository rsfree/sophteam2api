package api

// 实测：引擎的 context_usage_ratio 与输入 token 不成统一比例，17 个模型的
// 斜率分成两簇，中间没有过渡值（Codex 标定，2026-12-12，36 次采样）：
//
//	A 簇  0.245 ~ 0.294 字符/估算 token   → ratio × 200,000 ≈ tokens
//	B 簇  1.321 ~ 1.468 字符/估算 token   → ratio × 1,000,000 ≈ tokens
//
// 两簇相差 4.5 倍，最可能是 Qoder 内部按两套上下文窗口归一化（A 约 200K、
// B 约 1M）。列在同一 family 的模型也可能分属两簇（GLM-5.3 在 A、
// GLM-5.3-Flash 在 B），所以只能按模型名区分，无法用倍率或厂商推断。
//
// 未列出的模型退回 1e6（与引入本表前的行为一致），宁可保守也不凭空猜测。
const (
	scaleClusterA = 200_000.0
	scaleClusterB = 1_000_000.0
	scaleDefault  = 1_000_000.0
)

// usageScale 返回该引擎别名对应的 ratio → token 换算系数。
//
// 入参用引擎别名（gmodel 等）而不是显示名：别名是稳定标识，显示名可能随
// 版本变化。调用方应先用 resolveCodeModel 归一化。
func usageScale(alias string) float64 {
	switch alias {
	case "auto", "fast", "efficient",
		"gmodel", "gmodel_latest",
		"qmodel_38max", "qfmodel",
		"kmodel_latest",
		"mmodel_latest", "mmodel":
		return scaleClusterA
	default:
		return scaleDefault
	}
}
