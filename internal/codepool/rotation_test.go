package codepool

import (
	"context"
	"errors"
	"testing"
)

// newTestPool 构造 3 个可用账号的池（主账号 p1 + 备用 p2/p3）。
func newTestPool(t *testing.T) (*Pool, map[string]*fakeProv) {
	t.Helper()
	provs := map[string]*fakeProv{
		"p1": {logged: true, tok: "sat-p1"},
		"p2": {logged: true, tok: "sat-p2"},
		"p3": {logged: true, tok: "sat-p3"},
	}
	pool := New("", satZeroTpl(), provs["p1"], "p1")
	if _, err := pool.Add("p2", provs["p2"]); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Add("p3", provs["p3"]); err != nil {
		t.Fatal(err)
	}
	return pool, provs
}

// 轮询选号：连续取 SAT 应按游标依次轮到每个账号，而不是永远用第一个可用账号。
func TestRoundRobinSelection(t *testing.T) {
	pool, provs := newTestPool(t)
	pool.SetSchedule(ScheduleRoundRobin, 3) // 轮询是显式策略（默认 fill）；窗口取满 3 个号即旧的全局轮询
	var got []string
	for i := 0; i < 6; i++ {
		tok, _, err := pool.SATExpiring(context.Background())
		if err != nil {
			t.Fatalf("第 %d 次取 SAT: %v", i, err)
		}
		got = append(got, tok)
	}
	want := []string{"sat-p1", "sat-p2", "sat-p3", "sat-p1", "sat-p2", "sat-p3"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("轮询顺序 = %v，期望 %v", got, want)
		}
	}
	for name, p := range provs {
		if p.calls != 2 {
			t.Errorf("%s 调用次数 = %d，期望 2", name, p.calls)
		}
	}
}

// 同一选号槽（= 同一引擎会话）首次选中后 pin 住，后续续签沿用同一账号；新槽按游标轮询。
func TestPickSlotPinsAccount(t *testing.T) {
	pool, _ := newTestPool(t)
	pool.SetSchedule(ScheduleRoundRobin, 3) // 窗口取满 3 个号，新会话才有「下一个」可轮
	ctx1, slot1 := WithPickSlot(context.Background())
	tok1, _, err := pool.SATExpiring(ctx1)
	if err != nil {
		t.Fatal(err)
	}
	if ref := slot1.Get(); ref.ID == "" || ref.Label != "p1" {
		t.Fatalf("槽未记录首个账号: %+v", ref)
	}
	for i := 0; i < 3; i++ {
		tok, _, err := pool.SATExpiring(ctx1)
		if err != nil || tok != tok1 {
			t.Fatalf("pin 后应沿用同一账号: tok=%q err=%v", tok, err)
		}
	}
	// 另一个槽（新会话）从游标处继续，轮到 p2。
	ctx2, slot2 := WithPickSlot(context.Background())
	tok2, _, err := pool.SATExpiring(ctx2)
	if err != nil {
		t.Fatal(err)
	}
	if tok2 == tok1 || slot2.Get().Label != "p2" {
		t.Fatalf("新会话未轮询到下一个账号: tok=%q slot=%+v", tok2, slot2.Get())
	}
	// EnsurePickSlot 复用已有槽，不重置 pin。
	ctx3, slot3 := EnsurePickSlot(ctx1)
	if slot3 != slot1 {
		t.Fatal("EnsurePickSlot 应复用已有槽")
	}
	if tok, _, _ := pool.SATExpiring(ctx3); tok != tok1 {
		t.Fatalf("复用槽后应仍 pin 在 %q，得到 %q", tok1, tok)
	}
}

// pin 的账号冷却（402）后，同一槽沿槽内账号顺序换到下一个可用账号并更新槽。
func TestPinnedAccountFailureFailsOverAndUpdatesSlot(t *testing.T) {
	pool, provs := newTestPool(t)
	ctx, slot := WithPickSlot(context.Background())
	tok, _, err := pool.SATExpiring(ctx)
	if err != nil || tok != "sat-p1" {
		t.Fatalf("首取 = %q err=%v", tok, err)
	}
	provs["p1"].err = errors.New("quota_exhausted（quota_exhausted, http 402）")
	tok, _, err = pool.SATExpiring(ctx)
	if err != nil || tok != "sat-p2" {
		t.Fatalf("p1 冷却后应换到 p2: tok=%q err=%v", tok, err)
	}
	if ref := slot.Get(); ref.Label != "p2" {
		t.Fatalf("槽应更新为 p2: %+v", ref)
	}
	if p1 := provs["p1"]; p1.calls != 2 {
		t.Fatalf("p1 应只多调一次（失败即冷却）: calls=%d", p1.calls)
	}
	// 后续续签稳定在 p2，不再碰冷却中的 p1。
	tok, _, err = pool.SATExpiring(ctx)
	if err != nil || tok != "sat-p2" || provs["p1"].calls != 2 {
		t.Fatalf("冷却后不应再碰 p1: tok=%q p1.calls=%d err=%v", tok, provs["p1"].calls, err)
	}
}

// 选号结果写入事件流（pick 事件带账号 ID/标签），便于面板排查。
func TestPickEventCarriesAccount(t *testing.T) {
	pool, _ := newTestPool(t)
	if _, _, err := pool.SATExpiring(context.Background()); err != nil {
		t.Fatal(err)
	}
	evs := pool.Events(0)
	for _, e := range evs {
		if e.Kind == "pick" && e.AccountID != "" && e.AccountLabel != "" {
			return
		}
	}
	t.Fatalf("事件流缺少带账号的 pick 事件: %+v", evs)
}
