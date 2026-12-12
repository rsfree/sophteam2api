package pool

import (
	"fmt"
	"testing"
	"time"
)

// 1) 模型台账过滤：403 模型未开通后，该账号不再被选来跑该模型。
func TestModelLedgerFiltersPick(t *testing.T) {
	p := New(DefaultConfig(), "")
	a, _ := p.Add("stkp-aaaa1111", "A", nil, nil, nil)
	b, _ := p.Add("stkp-bbbb2222", "B", nil, nil, nil)

	act := p.NoteError(a, "M", 403, `{"error":{"code":"MODEL_NOT_IN_TOKEN_PLAN"}}`)
	if act.Kind != KindModelNotEntitel {
		t.Fatalf("期望 model_not_entitled，得到 %s", act.Kind)
	}

	for i := 0; i < 50; i++ {
		got := p.Pick("M", map[string]bool{})
		if got == nil {
			t.Fatal("应能选到 B")
		}
		if got.ID == a.ID {
			t.Fatalf("A 对模型 M 已打台账，不应被选中")
		}
	}
	if !a.Healthy(time.Now()) {
		t.Fatal("403 模型未开通不应影响账号健康")
	}
	_ = b
}

// 2) 全池无权限：Pick 返回 nil（不能靠兜底碰运气再打一次上游）。
func TestPickNilWhenNoAccountEntitled(t *testing.T) {
	p := New(DefaultConfig(), "")
	a, _ := p.Add("stkp-aaaa1111", "A", nil, nil, nil)
	b, _ := p.Add("stkp-bbbb2222", "B", nil, nil, nil)
	p.NoteError(a, "M2", 403, `{"error":{"code":"MODEL_NOT_IN_TOKEN_PLAN"}}`)
	p.NoteError(b, "M2", 403, `{"error":{"code":"MODEL_NOT_IN_TOKEN_PLAN"}}`)
	if got := p.Pick("M2", map[string]bool{}); got != nil {
		t.Fatalf("全池无权限时应返回 nil，实际选中 %s", got.Label)
	}
}

// 3) 402 硬冷却对齐次日 04:00。
func TestHardCreditCooldown(t *testing.T) {
	p := New(DefaultConfig(), "")
	a, _ := p.Add("stkp-aaaa1111", "A", nil, nil, nil)
	p.NoteError(a, "M", 402, "余额不足")
	if a.CooldownKind != CoolHard {
		t.Fatalf("期望 hard_credit，得到 %s", a.CooldownKind)
	}
	// 不能断言「至少 1 小时」：冷却对齐全平台重置时刻（北京时间 04:00
	// = UTC 20:00），在该时刻前一小时内运行时距重置本就不足 1 小时，
	// CI 曾因此在 UTC 03:41 误报。改为校验「精确对齐 + 在未来」。
	// 冷却按运行环境的本地时区对齐全平台重置时刻（次日 04:00）。
	// 生产容器是 CST、CI 是 UTC，所以这里必须用 time.Local 断言，
	// 写死时区会让两边其中之一必然失败。
	until := a.CooldownUntil
	local := until.In(time.Local)
	if local.Hour() != 4 || local.Minute() != 0 || local.Second() != 0 {
		t.Fatalf("冷却应对齐本地 04:00，得到 %v（本地 %v）", until, local)
	}
	if !until.After(time.Now()) {
		t.Fatalf("冷却时间必须在未来，得到 %v", until)
	}
}

// 4) 429 指数退避。
func TestSoftRateBackoffGrows(t *testing.T) {
	p := New(DefaultConfig(), "")
	a, _ := p.Add("stkp-aaaa1111", "A", nil, nil, nil)
	d1 := p.softDuration(a)
	p.NoteError(a, "M", 429, "")
	d2 := p.softDuration(a)
	if d2 <= d1 {
		t.Fatalf("退避未增长: %v -> %v", d1, d2)
	}
}

// 5) 连续 5xx 触发熔断。
func TestBreakerTrips(t *testing.T) {
	cfg := DefaultConfig()
	cfg.BreakerThreshold = 3
	p := New(cfg, "")
	a, _ := p.Add("stkp-aaaa1111", "A", nil, nil, nil)
	for i := 0; i < 3; i++ {
		p.NoteError(a, "M", 500, "boom")
	}
	if !time.Now().Before(a.BreakerUntil) {
		t.Fatalf("熔断未触发（fails=%d）", a.BreakerFails)
	}
}

// 6) 401 自动禁用。
func TestCredsDeadDisables(t *testing.T) {
	p := New(DefaultConfig(), "")
	a, _ := p.Add("stkp-aaaa1111", "A", nil, nil, nil)
	p.NoteError(a, "M", 401, "授权信息不正确")
	if a.Enabled {
		t.Fatal("401 应自动禁用")
	}
}

// 7) 400 不罚号、不换号。
func TestBadRequestNoPenalty(t *testing.T) {
	p := New(DefaultConfig(), "")
	a, _ := p.Add("stkp-aaaa1111", "A", nil, nil, nil)
	act := p.NoteError(a, "M", 400, "bad params")
	if act.RetryOther {
		t.Fatal("400 不应换号")
	}
	if !a.Healthy(time.Now()) {
		t.Fatal("400 不应影响账号健康")
	}
}

// 8) 三种策略均可选号；sequential_exhaust 收敛到同一个号。
func TestStrategies(t *testing.T) {
	p := New(DefaultConfig(), "")
	for i := 0; i < 3; i++ {
		p.Add(fmt.Sprintf("stkp-key-%04d", i), fmt.Sprintf("A%d", i), nil, nil, nil)
	}
	for _, s := range []string{WeightedRandom, RoundRobin, SequentialExhaust} {
		if err := p.SetStrategy(s); err != nil {
			t.Fatalf("策略 %s: %v", s, err)
		}
		if got := p.Pick("X", map[string]bool{}); got == nil {
			t.Fatalf("策略 %s 选号失败", s)
		}
	}
}

// 9) 加权随机应覆盖全部账号（不能饿死）。
func TestWeightedDistribution(t *testing.T) {
	p := New(DefaultConfig(), "")
	for i := 0; i < 3; i++ {
		p.Add(fmt.Sprintf("stkp-key-%04d", i), fmt.Sprintf("A%d", i), nil, nil, nil)
	}
	seen := map[string]int{}
	for i := 0; i < 300; i++ {
		if got := p.Pick("X", map[string]bool{}); got != nil {
			seen[got.ID]++
		}
	}
	if len(seen) != 3 {
		t.Fatalf("分布不均，仅覆盖 %d 个账号: %v", len(seen), seen)
	}
}

// 10) 全冷却兜底取最早恢复者。
func TestEarliestExpiryFallback(t *testing.T) {
	p := New(DefaultConfig(), "")
	a, _ := p.Add("stkp-aaaa1111", "A", nil, nil, nil)
	b, _ := p.Add("stkp-bbbb2222", "B", nil, nil, nil)
	now := time.Now()
	b.CooldownUntil = now.Add(time.Hour)
	a.CooldownUntil = now.Add(10 * time.Second)
	got := p.Pick("X", map[string]bool{})
	if got == nil || got.ID != a.ID {
		t.Fatalf("应选最早恢复的 A，实际 %v", got)
	}
}

// 11) 落盘与恢复。
func TestSaveLoadRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/pool.json"
	p := New(DefaultConfig(), path)
	a, _ := p.Add("stkp-aaaa1111", "A", nil, nil, nil)
	p.NoteError(a, "M", 403, `{"error":{"code":"MODEL_NOT_IN_TOKEN_PLAN"}}`)
	p.NoteSuccess(a, "GLM-5.2", Usage{TotalTokens: 42})
	if err := p.Save(true); err != nil {
		t.Fatalf("save: %v", err)
	}

	q := New(DefaultConfig(), path)
	if err := q.Load(); err != nil {
		t.Fatalf("load: %v", err)
	}
	all := q.All()
	if len(all) != 1 {
		t.Fatalf("应有 1 个账号，实际 %d", len(all))
	}
	if _, ok := all[0].ModelBlocked["M"]; !ok {
		t.Fatal("模型台账未恢复")
	}
	if all[0].TotalTokens != 42 {
		t.Fatalf("统计未恢复: %d", all[0].TotalTokens)
	}
	if all[0].InFlight != 0 {
		t.Fatal("在途计数不应跨重启保留")
	}
}
