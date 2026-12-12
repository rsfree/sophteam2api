package pool

import (
	"testing"
	"time"
)

func TestKindOf(t *testing.T) {
	cases := []struct{ key, want string }{
		{"stkp-test-0001", KindCP},
		{"3ae_test0001", KindProject},
		{"rawtest0001", KindPayg},
		{"", KindPayg},
	}
	for _, c := range cases {
		if got := KindOf(c.key); got != c.want {
			t.Errorf("KindOf(%q) = %q，期望 %q", c.key, got, c.want)
		}
	}
}

// 按量密钥 402 是「余额不足」，充值即恢复，不能锁到次日。
func TestPayg402UsesBalanceCooldown(t *testing.T) {
	cfg := DefaultConfig()
	cfg.BalanceCooldown = 15 * time.Minute
	p := New(cfg, "")
	a, _ := p.Add("3ae_balance", "项目键", nil, nil, nil)
	act := p.NoteError(a, "GLM-5.2", 402, `{"status":20109,"message":"余额不足"}`)

	if a.CooldownKind != CoolBalance {
		t.Fatalf("期望 %s，得到 %s", CoolBalance, a.CooldownKind)
	}
	if d := time.Until(a.CooldownUntil); d > 16*time.Minute || d <= 0 {
		t.Fatalf("冷却时长不符: %v", d)
	}
	if act.Cooldown != CoolBalance {
		t.Fatalf("Action 冷却种类不符: %s", act.Cooldown)
	}
}

// 订阅密钥 402 仍按日对齐，语义不变。
func TestCP402StillDaily(t *testing.T) {
	p := New(DefaultConfig(), "")
	a, _ := p.Add("stkp-aaaa", "CP", nil, nil, nil)
	p.NoteError(a, "GLM-5.2", 402, "余额不足")
	if a.CooldownKind != CoolHard {
		t.Fatalf("期望 %s，得到 %s", CoolHard, a.CooldownKind)
	}
	// 不能断言「至少 1 小时」：冷却对齐全平台重置时刻（北京时间 04:00
	// = UTC 20:00），在该时刻前一小时内运行时距重置本就不足 1 小时，
	// CI 曾因此在 UTC 03:41 误报。改为校验「精确对齐 + 在未来」。
	until := a.CooldownUntil
	bj := until.In(time.FixedZone("CST", 8*3600))
	if bj.Hour() != 4 || bj.Minute() != 0 || bj.Second() != 0 {
		t.Fatalf("冷却应对齐北京时间 04:00，得到 %v（北京 %v）", until, bj)
	}
	if !until.After(time.Now()) {
		t.Fatalf("冷却时间必须在未来，得到 %v", until)
	}
}

// 账号级入口：显式配置优先，否则回落全局。
func TestSetMetaBase(t *testing.T) {
	p := New(DefaultConfig(), "")
	a, _ := p.Add("rawtest0001", "", nil, nil, nil)
	if got := a.Base("https://www.sophnet.com/api/open-apis"); got != "https://www.sophnet.com/api/open-apis" {
		t.Fatalf("默认应回落全局，得到 %s", got)
	}
	if _, ok := p.SetMeta(a.ID, "https://api.sophnet.com/", KindPayg); !ok {
		t.Fatal("SetMeta 应命中")
	}
	if a.BaseURL != "https://api.sophnet.com" {
		t.Fatalf("基址应去掉尾斜杠，得到 %q", a.BaseURL)
	}
	if a.Base("https://www.sophnet.com/api/open-apis") != "https://api.sophnet.com" {
		t.Fatal("账号入口应优先于全局")
	}
	if a.KindOrDefault() != KindPayg {
		t.Fatalf("Kind 未生效: %s", a.KindOrDefault())
	}
}
