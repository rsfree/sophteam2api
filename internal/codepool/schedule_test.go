package codepool

import (
	"context"
	"errors"
	"testing"
)

// 默认调度策略（fill）：紧着第一个号刷——连续取 SAT 全落 p1；p1 402 冷却后才换 p2，
// 且不会碰窗口外的 p3。
func TestFillModeSticksToFirstAccount(t *testing.T) {
	pool, provs := newTestPool(t)
	if m, b := pool.Schedule(); m != ScheduleFill || b != 1 {
		t.Fatalf("默认调度 = (%s,%d)，期望 (fill,1)", m, b)
	}
	for i := 0; i < 6; i++ {
		tok, _, err := pool.SATExpiring(context.Background())
		if err != nil || tok != "sat-p1" {
			t.Fatalf("第 %d 次取 SAT = %q err=%v，期望一直 sat-p1", i, tok, err)
		}
	}
	if provs["p1"].calls != 6 || provs["p2"].calls != 0 || provs["p3"].calls != 0 {
		t.Fatalf("calls p1=%d p2=%d p3=%d，期望 6/0/0", provs["p1"].calls, provs["p2"].calls, provs["p3"].calls)
	}
	// p1 耗尽（402）→ 换 p2，之后稳定在 p2（不回头、也不碰 p3）。
	provs["p1"].err = errors.New("quota_exhausted（quota_exhausted, http 402）")
	tok, _, err := pool.SATExpiring(context.Background())
	if err != nil || tok != "sat-p2" {
		t.Fatalf("p1 冷却后应换到 p2: tok=%q err=%v", tok, err)
	}
	for i := 0; i < 4; i++ {
		if tok, _, err := pool.SATExpiring(context.Background()); err != nil || tok != "sat-p2" {
			t.Fatalf("应持续使用 p2: tok=%q err=%v", tok, err)
		}
	}
	if provs["p1"].calls != 7 || provs["p2"].calls != 5 || provs["p3"].calls != 0 {
		t.Fatalf("calls p1=%d p2=%d p3=%d，期望 7/5/0", provs["p1"].calls, provs["p2"].calls, provs["p3"].calls)
	}
}

// fill 模式下会话 pin 在 p1；p1 冷却后同一选号槽换到 p2 并更新 pin。
func TestFillModePinnedSlotMovesOnExhaust(t *testing.T) {
	pool, provs := newTestPool(t)
	ctx, slot := WithPickSlot(context.Background())
	if tok, _, err := pool.SATExpiring(ctx); err != nil || tok != "sat-p1" || slot.Get().Label != "p1" {
		t.Fatalf("首取 = %q slot=%+v err=%v", tok, slot.Get(), err)
	}
	if tok, _, _ := pool.SATExpiring(ctx); tok != "sat-p1" {
		t.Fatalf("pin 后应沿用 p1，得到 %q", tok)
	}
	provs["p1"].err = errors.New("quota_exhausted（quota_exhausted, http 402）")
	if tok, _, err := pool.SATExpiring(ctx); err != nil || tok != "sat-p2" || slot.Get().Label != "p2" {
		t.Fatalf("p1 冷却后槽应换到 p2: tok=%q slot=%+v err=%v", tok, slot.Get(), err)
	}
}

// rr + batch：只在调度窗口（前 batch 个可用号）内轮询；窗口外的号休眠。
// 窗口内第一个号冷却后，后面的号自动补进窗口。
func TestBatchWindowRoundRobin(t *testing.T) {
	pool, provs := newTestPool(t) // p1, p2, p3
	if err := pool.SetSchedule(ScheduleRoundRobin, 2); err != nil {
		t.Fatal(err)
	}
	var got []string
	for i := 0; i < 6; i++ {
		tok, _, err := pool.SATExpiring(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, tok)
	}
	want := []string{"sat-p1", "sat-p2", "sat-p1", "sat-p2", "sat-p1", "sat-p2"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("窗口内轮询 = %v，期望 %v", got, want)
		}
	}
	if provs["p3"].calls != 0 {
		t.Fatalf("窗口外 p3 不应被调用: calls=%d", provs["p3"].calls)
	}
	// p1 冷却 → 窗口变成 [p2, p3]，开始轮询 p2 / p3。
	provs["p1"].err = errors.New("quota_exhausted（quota_exhausted, http 402）")
	seen := map[string]int{}
	for i := 0; i < 4; i++ {
		tok, _, err := pool.SATExpiring(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		seen[tok]++
	}
	if seen["sat-p2"] != 2 || seen["sat-p3"] != 2 {
		t.Fatalf("p1 冷却后应轮询 p2/p3 各 2 次，实际 %v", seen)
	}
}

// 调度策略落盘：面板改的值重启后仍在；且落盘值优先于启动 env 默认值。
func TestSchedulePersistedAndOverridesDefaults(t *testing.T) {
	dir := t.TempDir()
	pool := New(dir, satZeroTpl(), &fakeProv{logged: true}, "primary")
	if err := pool.SetSchedule(ScheduleRoundRobin, 4); err != nil {
		t.Fatal(err)
	}
	pool2 := New(dir, satZeroTpl(), &fakeProv{logged: true}, "primary")
	pool2.SetScheduleDefaults(ScheduleFill, 9) // 模拟 env 默认
	if err := pool2.Load(); err != nil {
		t.Fatal(err)
	}
	if m, b := pool2.Schedule(); m != ScheduleRoundRobin || b != 4 {
		t.Fatalf("重启后调度 = (%s,%d)，期望落盘的 (rr,4)", m, b)
	}
	// 没有落盘时，env 默认生效。
	dir2 := t.TempDir()
	pool3 := New(dir2, satZeroTpl(), &fakeProv{logged: true}, "primary")
	pool3.SetScheduleDefaults("rr", 7)
	if err := pool3.Load(); err != nil {
		t.Fatal(err)
	}
	if m, b := pool3.Schedule(); m != ScheduleRoundRobin || b != 7 {
		t.Fatalf("无落盘时应取默认 (rr,7)，实际 (%s,%d)", m, b)
	}
}

// 非法调度参数报错且不改现状；空 mode / 0 batch 表示该项不改。
func TestSetScheduleValidation(t *testing.T) {
	pool := New("", satZeroTpl(), &fakeProv{logged: true}, "primary")
	if err := pool.SetSchedule("bogus", 0); err == nil {
		t.Fatal("未知 mode 应报错")
	}
	if err := pool.SetSchedule("", -3); err == nil {
		t.Fatal("负 batch 应报错")
	}
	if m, b := pool.Schedule(); m != ScheduleFill || b != 1 {
		t.Fatalf("非法参数不应改动现状: (%s,%d)", m, b)
	}
	if err := pool.SetSchedule("", 3); err != nil {
		t.Fatal(err)
	}
	if m, b := pool.Schedule(); m != ScheduleFill || b != 3 {
		t.Fatalf("只改 batch 应保留 mode: (%s,%d)", m, b)
	}
	pool.SetScheduleDefaults("bogus", -1)
	if m, b := pool.Schedule(); m != ScheduleFill || b != 3 {
		t.Fatalf("非法默认值不应改动现状: (%s,%d)", m, b)
	}
}

// 视图的 in_window 标记当前调度窗口内的账号（面板「调度中」）。
func TestListMarksWindowAccounts(t *testing.T) {
	pool, _ := newTestPool(t) // 默认 fill, batch 1 → 窗口只有 p1
	count := func() (n int, labels []string) {
		for _, v := range pool.List() {
			if v.InWindow {
				n++
				labels = append(labels, v.Label)
			}
		}
		return
	}
	if n, labels := count(); n != 1 || labels[0] != "p1" {
		t.Fatalf("fill/batch1 窗口应只有 p1: %v", labels)
	}
	if err := pool.SetSchedule(ScheduleFill, 2); err != nil {
		t.Fatal(err)
	}
	if n, labels := count(); n != 2 || labels[0] != "p1" || labels[1] != "p2" {
		t.Fatalf("batch2 窗口应含 p1,p2: %v", labels)
	}
}
