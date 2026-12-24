package codepool

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rsfree/sophteam2api/internal/sat"
)

func BenchmarkPick104(b *testing.B) {
	p := New("", satZeroTpl(), nil, "")
	for i := range 104 {
		v, err := p.Add(fmt.Sprint(i), &fakeProv{logged: true})
		if err != nil {
			b.Fatal(err)
		}
		p.SetQuota(v.ID, Quota{Prepaid: new(float64((i * 37) % 104))})
	}
	p.SetScheduleDefaults(ScheduleFill, 2)
	ctx := b.Context()
	for b.Loop() {
		if _, err := p.SAT(ctx); err != nil {
			b.Fatal(err)
		}
	}
}

func TestConcurrentPoolOperations(t *testing.T) {
	p := New("", satZeroTpl(), &refreshProv{fakeProv: fakeProv{logged: true}}, "a")
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 500 {
			p.SetEnabled("primary", true)
			p.SetLabel("primary", "b")
		}
	}()
	ctx, _ := WithPickSlot(t.Context())
	for range 500 {
		p.SAT(ctx)
		p.KeepAliveOnce(ctx, 0)
	}
	<-done
}

func TestWindowRankAndAvailablePrepaid(t *testing.T) {
	p := New("", satZeroTpl(), nil, "")
	var ids []string
	for i, amount := range []float64{7, 1.25, 0.50, 1.25, 9, 13, 12, 33, 13, 0, 2} {
		v, err := p.Add(fmt.Sprint(i), &fakeProv{logged: i != 5})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, v.ID)
		p.SetQuota(v.ID, Quota{Prepaid: &amount})
	}
	p.SetEnabled(ids[4], false)
	p.markResult(p.accounts[6], errors.New("401"))
	p.markResult(p.accounts[2], errors.New("401"))
	expireCooldown(p, ids[2]) // 已可用，仍按连败排后
	// 旧快照（无 prepaid 字段，只有赠送余额）与排序同口径：按赠金近似参与排序，
	// 也按 0.25 近似计入 available_prepaid，并用 estimated 标明个数。
	p.SetQuota(ids[7], Quota{Gift: 0.25})
	order := []int{9, 7, 1, 3, 10, 0, 8, 2}
	for _, batch := range []int{1, 2, 5, 8, 9, 100} {
		p.SetScheduleDefaults(ScheduleRoundRobin, batch)
		rows, st := p.ListAndStats()
		if st["available"] != 8 || st["available_prepaid_known"] != 8 || st["available_prepaid"] != float64(25.25) || st["available_prepaid_estimated"] != 1 {
			t.Fatalf("可用号统计错误 %v", st)
		}
		win := st["window"].([]string)
		if len(win) != min(batch, len(order)) {
			t.Fatalf("batch=%d window=%v", batch, win)
		}
		for i, row := range rows {
			rank := slices.Index(order[:len(win)], i) + 1
			if row.WindowRank != rank || row.InWindow != (rank > 0) || (rank > 0 && win[rank-1] != row.ID) {
				t.Fatalf("batch=%d rank=%d window=%v row=%+v", batch, rank, win, row)
			}
		}
	}
}

func TestExhaustedQuotaSnapshot(t *testing.T) {
	dir := t.TempDir()
	fail := fmt.Errorf("取租约: %w", &sat.APIError{Status: 402, Code: "quota_exhausted"})
	prov := &fakeProv{logged: true, err: fail}
	p := New(dir, satZeroTpl(), prov, "primary")
	p.SetQuota("primary", Quota{Prepaid: new(9.96), Gift: 9.96})
	before := p.List()[0]
	if _, err := p.SAT(t.Context()); err == nil {
		t.Fatal("应耗尽")
	}
	if *before.Prepaid != 9.96 {
		t.Fatal("已返回快照被修改")
	}
	p = New(dir, satZeroTpl(), prov, "primary")
	if err := p.Load(); err != nil {
		t.Fatal(err)
	}
	if v := p.List()[0]; v.Prepaid == nil || *v.Prepaid != 0 || v.Gift != 9.96 || !v.Cooling {
		t.Fatalf("402 后重载快照异常 %+v", v)
	}
	p.ResetCooldown("primary")
	prov.err = nil
	if _, err := p.SAT(t.Context()); err != nil {
		t.Fatal(err)
	}
	if *p.List()[0].Prepaid != 0 {
		t.Fatal("成功取 SAT 不能推测新余额")
	}
	p.SetQuota("primary", Quota{Prepaid: new(22.4)})
	a := p.accounts[0]
	p.markResult(a, &sat.APIError{Status: 401, Code: "unauthorized", Desc: "request 402"})
	if time.Until(a.CooldownUntil) > 2*time.Minute {
		t.Error("错误描述中包含 402，不应把 401 误判为配额耗尽")
	}
	if *p.List()[0].Prepaid != 22.4 {
		t.Fatal("无关错误清零了充值后的快照")
	}
	p.markResult(a, err402)
	if *p.List()[0].Prepaid != 0 {
		t.Fatal("晚到的 402 未修正余额")
	}
	p.SetQuota("primary", Quota{Gift: 5})
	p.markResult(a, fail)
	if p.List()[0].Prepaid != nil {
		t.Fatal("旧快照不应补写 prepaid")
	}
}

func TestCriticalEventsSurviveTraffic(t *testing.T) {
	p := New("", satZeroTpl(), &fakeProv{logged: true, err: err402}, "bad")
	for range 300 {
		p.SAT(t.Context())
	}
	p.ResetCooldown("primary")
	for _, label := range []string{"a", "b"} {
		if _, err := p.Add(label, &fakeProv{logged: true, tok: label}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := p.SAT(t.Context()); err != nil {
		t.Fatal(err)
	}
	p.SetScheduleDefaults(ScheduleRoundRobin, 2)
	var last string
	for range 1000 {
		var err error
		last, err = p.SAT(t.Context())
		if err != nil {
			t.Fatal(err)
		}
	}
	evs := p.Events(100)
	count := map[string]int{}
	for i, e := range evs {
		count[e.Kind]++
		if i > 0 && e.At.After(evs[i-1].At) {
			t.Fatal("动态未按时间倒序")
		}
		if (e.Kind == "pick" || e.Kind == "ok") && e.AccountLabel != last {
			t.Fatalf("最近账号应为 %s，得到 %+v", last, e)
		}
		if e.Kind == "switch" && (!strings.Contains(e.Message, "bad") || e.AccountLabel != "a") {
			t.Fatalf("换号缺失来源或目标 %+v", e)
		}
	}
	for kind, n := range map[string]int{"add": 2, "fail": 2, "exhausted": 1, "reset": 1, "switch": 1, "pick": 1, "ok": 1} {
		if count[kind] != n {
			t.Fatalf("事件 %s 应有 %d 条，实际 %v", kind, n, count)
		}
	}
	if recent := p.Events(1); len(recent) != 1 || recent[0].Kind != "ok" {
		t.Fatalf("最新事件 %v", recent)
	}
}

func TestKeepAliveSummary(t *testing.T) {
	p := New("", satZeroTpl(), nil, "")
	for i := range 104 {
		s := &refreshProv{fakeProv: fakeProv{logged: true}}
		if i < 2 {
			s.refreshErr = errors.New("expired")
		}
		if _, err := p.Add(fmt.Sprint(i), s); err != nil {
			t.Fatal(err)
		}
	}
	p.KeepAliveOnce(t.Context(), time.Minute)
	var summaries, failures int
	for _, e := range p.Events(0) {
		if e.Kind != "keepalive" {
			continue
		}
		if e.Level == "error" && e.AccountID != "" {
			failures++
		}
		if e.Level == "info" && e.AccountID == "" && strings.Contains(e.Message, "成功 102") && strings.Contains(e.Message, "失败 2") {
			summaries++
		}
	}
	if summaries != 1 || failures != 2 {
		t.Fatalf("汇总 %d，失败明细 %d", summaries, failures)
	}
}
