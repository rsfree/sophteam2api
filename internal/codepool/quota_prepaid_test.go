package codepool

import (
	"testing"
)

// 预付余额（充值 + 赠送，可用余额扣掉信控）要随额度快照持久化并透出到视图：
// 面板「预付余额」列据此区分「已知为 0（租约必 402）」与「旧快照未知（nil）」。
func TestQuotaPrepaidPersistedAndExposed(t *testing.T) {
	dir := t.TempDir()
	pool := New(dir, satZeroTpl(), &fakeProv{logged: true}, "主账号")
	if _, err := pool.Add("acc", &fakeProv{logged: true}); err != nil {
		t.Fatal(err)
	}
	id := p2id(pool)
	prepaid := 5.49
	if !pool.SetQuota(id, Quota{
		PlanCode: "REWARD", QuotaCredits: 2800, RemainCredits: 2799,
		Balance: 105.49, Gift: 5.49, Prepaid: &prepaid, CreditLimit: 100,
		QuotaAt: "2026-12-24T20:22:25+08:00",
	}) {
		t.Fatal("SetQuota 应成功")
	}
	var v *View
	for _, x := range pool.List() {
		if x.ID == id {
			x := x
			v = &x
		}
	}
	if v == nil || v.Prepaid == nil || *v.Prepaid != 5.49 || v.CreditLimit != 100 || v.Gift != 5.49 {
		t.Fatalf("视图未透出预付余额: %+v", v)
	}

	// 重新 Load：预付余额与信控额度必须还在（落在 code-accounts.json 的 quota 里）。
	pool2 := New(dir, satZeroTpl(), &fakeProv{logged: true}, "主账号")
	if err := pool2.Load(); err != nil {
		t.Fatal(err)
	}
	for _, x := range pool2.List() {
		if x.ID == id {
			if x.Prepaid == nil || *x.Prepaid != 5.49 || x.CreditLimit != 100 {
				t.Fatalf("重启后预付余额丢失: %+v", x)
			}
			return
		}
	}
	t.Fatal("重启后账号丢失")
}

// 旧快照（没有 prepaid 字段）→ 视图 Prepaid 必须是 nil（面板显示「未知」而不是误导性的 ¥0）。
func TestQuotaLegacySnapshotPrepaidUnknown(t *testing.T) {
	pool := New(t.TempDir(), satZeroTpl(), &fakeProv{logged: true}, "主账号")
	if _, err := pool.Add("old", &fakeProv{logged: true}); err != nil {
		t.Fatal(err)
	}
	id := p2id(pool)
	pool.SetQuota(id, Quota{
		PlanCode: "REWARD", QuotaCredits: 2400, RemainCredits: 2400,
		Balance: 99.38, QuotaAt: "2026-12-14T20:22:25+08:00",
	})
	for _, x := range pool.List() {
		if x.ID == id {
			if x.Prepaid != nil {
				t.Fatalf("旧快照不应有预付余额: %v", *x.Prepaid)
			}
			return
		}
	}
	t.Fatal("账号丢失")
}
