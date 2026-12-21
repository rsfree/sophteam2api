package code

import "testing"

// EffectiveContextWindow 复现引擎的两条实测规则（qodercli 1.1.71）：
// 1) --context-window 只接受模型可用档位，不匹配回退模型默认窗口；
// 2) 不传 flag 时生效窗口 = maxInputTokens。
func TestEffectiveContextWindow(t *testing.T) {
	cases := []struct {
		name       string
		alias      string
		configured int
		want       int
	}{
		{"1M 档传 1M", "dfmodel", 1_000_000, 1_000_000},
		{"1M 档传 400K", "dfmodel", 400_000, 400_000},
		{"1M 档不传 flag 默认 1M", "dfmodel", 0, 1_000_000},
		{"180K 档传 1M 生效 1M", "mmodel_latest", 1_000_000, 1_000_000},
		{"180K 档传 400K", "gmodel", 400_000, 400_000},
		{"180K 档不传 flag 默认 180K", "mmodel_latest", 0, 180_000},
		{"180K 档 GLM-5.3", "gmodel", 0, 180_000},
		{"180K 档 GLM-5.4", "gmodel_latest", 0, 180_000},
		{"200K 档 Auto 传 1M", "auto", 1_000_000, 1_000_000},
		{"200K 档 Auto 不传 flag 默认 200K", "auto", 0, 200_000},
		{"200K 档 Fast 不传 flag", "fast", 0, 200_000},
		{"efficient 传 1M 被忽略回退 200K", "efficient", 1_000_000, 200_000},
		{"efficient 传 400K 被忽略回退 200K", "efficient", 400_000, 200_000},
		{"efficient 传 200K", "efficient", 200_000, 200_000},
		{"efficient 不传 flag 默认 200K", "efficient", 0, 200_000},
		{"非法档位 300K 回退模型默认（180K 档）", "mmodel_latest", 300_000, 180_000},
		{"非法档位 300K 回退模型默认（1M 档）", "dfmodel", 300_000, 1_000_000},
		{"未知模型不传 flag 默认 1M", "brand-new-model", 0, 1_000_000},
		{"未知模型传 400K", "brand-new-model", 400_000, 400_000},
		{"别名大小写与空白归一", "  GModel_Latest ", 0, 180_000},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := EffectiveContextWindow(c.alias, c.configured); got != c.want {
				t.Fatalf("EffectiveContextWindow(%q, %d) = %d，期望 %d", c.alias, c.configured, got, c.want)
			}
		})
	}
}
