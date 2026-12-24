package codepool

import (
	"errors"
	"testing"
	"time"
)

// 取 SAT 成功 / 失败累计次数（requests / errors）随索引落盘：重启后保留，
// 面板「请求 / 错误」列不再因重启清零。
// 成功计数按 countSaveInterval 节流落盘（重启最多丢最后 ~30 秒），
// 失败（进入冷却）与冷却中的并发重复失败按窗口节流后落盘，均不抬高退避指数。
func TestRequestCountsPersistedAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	prov := &fakeProv{logged: true, tok: "sat-p"}
	pool := New(dir, satZeroTpl(), prov, "primary")
	ctx := t.Context()

	reload := func() *View {
		t.Helper()
		p2 := New(dir, satZeroTpl(), &fakeProv{logged: true, tok: "sat-p"}, "primary")
		if err := p2.Load(); err != nil {
			t.Fatal(err)
		}
		v := primaryView(p2)
		if v == nil {
			t.Fatal("缺少 primary 视图")
		}
		return v
	}

	// 成功 2 次：首次 success 时 savedAt 为零 → 立即落盘；第二次仍在 30s 节流窗口内 → 不写盘。
	for i := 0; i < 2; i++ {
		if _, err := pool.SAT(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if v := reload(); v.Requests != 1 || v.Errors != 0 {
		t.Fatalf("重启后成功计数=%d/%d，期望 1/0（第二次在节流窗口内未落盘）", v.Requests, v.Errors)
	}
	// 节流窗口过期后再成功一次 → 累计 3 次落盘。
	pool.mu.Lock()
	pool.accounts[0].savedAt = time.Now().Add(-countSaveInterval - time.Second)
	pool.mu.Unlock()
	if _, err := pool.SAT(ctx); err != nil {
		t.Fatal(err)
	}
	if v := reload(); v.Requests != 3 {
		t.Fatalf("节流窗口过期后应落盘 requests=3，得到 %d", v.Requests)
	}

	// 402 进入冷却：失败计数立即落盘，连败 1 与冷却状态并存。
	prov.err = err402
	if _, _, err := pool.SATExpiring(ctx); err == nil {
		t.Fatal("应失败")
	}
	if v := reload(); v.Requests != 3 || v.Errors != 1 || v.FailStreak != 1 || !v.Cooling {
		t.Fatalf("失败后重启状态异常 %+v", v)
	}

	// 冷却中的并发重复失败：只累加错误计数、不重复退避；窗口过期后落盘 errors=2。
	pool.mu.Lock()
	pool.accounts[0].savedAt = time.Now().Add(-countSaveInterval - time.Second)
	pool.mu.Unlock()
	pool.markResult(pool.accounts[0], errors.New("boom"))
	if v := reload(); v.Errors != 2 || v.FailStreak != 1 {
		t.Fatalf("冷却中重复失败：errors=%d streak=%d，期望 2/1", v.Errors, v.FailStreak)
	}
}
