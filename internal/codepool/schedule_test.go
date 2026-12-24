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

// 设置账号的额度快照（预付余额 = 赠送 + 充值）。
func setPrepaid(t *testing.T, pool *Pool, label string, v float64) {
	t.Helper()
	id := ""
	for _, x := range pool.List() {
		if x.Label == label {
			id = x.ID
		}
	}
	if id == "" {
		t.Fatalf("找不到账号 %s", label)
	}
	val := v
	if !pool.SetQuota(id, Quota{Prepaid: &val, Gift: v, QuotaAt: "2026-12-24T19:00:00+08:00"}) {
		t.Fatalf("SetQuota(%s) 失败", label)
	}
}

func windowLabels(pool *Pool) []string {
	var out []string
	for _, v := range pool.List() {
		if v.InWindow {
			out = append(out, v.Label)
		}
	}
	return out
}

// 窗口按「预付余额正排」排序：余额少的先刷，烧完（402 冷却）再换下一个；
// 余额多的（以及没有快照的未知号）排在后面。
func TestWindowSortedByPrepaidAscending(t *testing.T) {
	pool, provs := newTestPool(t) // p1, p2, p3（primary=p1 未设快照 → 未知）
	setPrepaid(t, pool, "p1", 30)
	setPrepaid(t, pool, "p2", 5)
	setPrepaid(t, pool, "p3", 10)

	// fill（默认 batch 1）→ 窗口第一个 = 余额最少的 p2。
	if got := windowLabels(pool); len(got) != 1 || got[0] != "p2" {
		t.Fatalf("窗口 = %v，期望 [p2]（余额 5 最少）", got)
	}
	if tok, _, err := pool.SATExpiring(context.Background()); err != nil || tok != "sat-p2" {
		t.Fatalf("首取 = %q err=%v，期望 sat-p2", tok, err)
	}
	for i := 0; i < 3; i++ {
		if tok, _, _ := pool.SATExpiring(context.Background()); tok != "sat-p2" {
			t.Fatalf("p2 未耗尽前应一直打 p2，得到 %q", tok)
		}
	}
	// p2 烧完（402）→ 换下一个余额最少的 p3（不是池序更靠前的 p1=30）。
	provs["p2"].err = err402
	if tok, _, err := pool.SATExpiring(context.Background()); err != nil || tok != "sat-p3" {
		t.Fatalf("p2 耗尽后应换到 p3: tok=%q err=%v", tok, err)
	}
	if got := windowLabels(pool); len(got) != 1 || got[0] != "p3" {
		t.Fatalf("p2 冷却后窗口 = %v，期望 [p3]", got)
	}
	// p3 也耗尽 → 才轮到余额 30 的 p1。
	provs["p3"].err = err402
	if tok, _, err := pool.SATExpiring(context.Background()); err != nil || tok != "sat-p1" {
		t.Fatalf("p3 耗尽后应轮到 p1: tok=%q err=%v", tok, err)
	}
}

// rr + batch=2：窗口 = 余额最低的 2 个号（p2=5, p3=10），余额高的 p1=30 休眠。
func TestWindowBatchTakesLowestPrepaid(t *testing.T) {
	pool, provs := newTestPool(t)
	setPrepaid(t, pool, "p1", 30)
	setPrepaid(t, pool, "p2", 5)
	setPrepaid(t, pool, "p3", 10)
	if err := pool.SetSchedule(ScheduleRoundRobin, 2); err != nil {
		t.Fatal(err)
	}
	if got := windowLabels(pool); len(got) != 2 || got[0] != "p2" || got[1] != "p3" {
		t.Fatalf("窗口 = %v，期望 [p2 p3]（余额最低的两个）", got)
	}
	var seq []string
	for i := 0; i < 4; i++ {
		tok, _, err := pool.SATExpiring(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		seq = append(seq, tok)
	}
	want := []string{"sat-p2", "sat-p3", "sat-p2", "sat-p3"}
	for i := range want {
		if seq[i] != want[i] {
			t.Fatalf("窗口内轮询 = %v，期望 %v", seq, want)
		}
	}
	if provs["p1"].calls != 0 {
		t.Fatalf("余额 30 的 p1 不应参与（休眠）: calls=%d", provs["p1"].calls)
	}
	// p2 烧完 → 窗口把余额第三低的 p1 补进来，继续轮询 p3 / p1。
	provs["p2"].err = err402
	seen := map[string]int{}
	for i := 0; i < 4; i++ {
		tok, _, err := pool.SATExpiring(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		seen[tok]++
	}
	if seen["sat-p3"] != 2 || seen["sat-p1"] != 2 {
		t.Fatalf("p2 耗尽后应轮询 p3/p1 各 2 次: %v", seen)
	}
}

// 没有额度快照（未知余额）的账号排在已知余额之后，即使它在池内更靠前。
func TestUnknownPrepaidSortedAfterKnown(t *testing.T) {
	pool, _ := newTestPool(t) // 只给 p2/p3 快照，primary(p1) 无快照 = 未知
	setPrepaid(t, pool, "p2", 10)
	setPrepaid(t, pool, "p3", 20)
	if got := windowLabels(pool); len(got) != 1 || got[0] != "p2" {
		t.Fatalf("窗口 = %v，期望 [p2]（未知余额的 primary 排后）", got)
	}
	if tok, _, err := pool.SATExpiring(context.Background()); err != nil || tok != "sat-p2" {
		t.Fatalf("应选 p2 而非未知余额的 primary: tok=%q err=%v", tok, err)
	}
	// batch=3 时三号同窗（未知余额的 primary 也在内）：fill 仍先打 p2（余额 10）。
	pool.SetSchedule(ScheduleFill, 3)
	if got := windowLabels(pool); len(got) != 3 {
		t.Fatalf("batch=3 窗口应含 3 个号: %v", got)
	}
	if tok, _, err := pool.SATExpiring(context.Background()); err != nil || tok != "sat-p2" {
		t.Fatalf("同窗内 fill 仍应挑余额最少的 p2: tok=%q err=%v", tok, err)
	}
}

// 主账号的禁用状态随索引持久化：重启/发版后不会被重新启用（不丢 panel 的「禁用」操作）。
func TestPrimaryDisabledPersisted(t *testing.T) {
	dir := t.TempDir()
	pool := New(dir, satZeroTpl(), &fakeProv{logged: true, tok: "sat-p"}, "primary")
	if !pool.SetEnabled("primary", false) {
		t.Fatal("SetEnabled(primary) 失败")
	}
	pool2 := New(dir, satZeroTpl(), &fakeProv{logged: true, tok: "sat-p"}, "primary")
	if err := pool2.Load(); err != nil {
		t.Fatal(err)
	}
	v := primaryView(pool2)
	if v == nil || v.Enabled {
		t.Fatalf("重启后主账号应仍为禁用: %+v", v)
	}
}
