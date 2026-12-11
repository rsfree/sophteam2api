package pool

import (
	"testing"
	"time"
)

func TestModelStatusThreeStates(t *testing.T) {
	p := New(Config{}, "")
	a, err := p.Add("stkp-test-key", "t", nil, nil, nil)
	if err != nil {
		t.Fatalf("Add: %v", err)
	}

	if got := p.ModelStatus("Never-Seen"); got != StatusUnknown {
		t.Fatalf("没试过的模型 = %q，期望 %q", got, StatusUnknown)
	}

	a.ModelOK["Good"] = time.Now()
	if got := p.ModelStatus("Good"); got != StatusAvailable {
		t.Fatalf("成功过的模型 = %q，期望 %q", got, StatusAvailable)
	}

	a.ModelBlocked["Denied"] = time.Now().Add(time.Hour)
	if got := p.ModelStatus("Denied"); got != StatusBlocked {
		t.Fatalf("被屏蔽的模型 = %q，期望 %q", got, StatusBlocked)
	}

	// 屏蔽过期必须回到可试（unknown），不能永久停在 blocked
	a.ModelBlocked["Denied"] = time.Now().Add(-time.Hour)
	if got := p.ModelStatus("Denied"); got != StatusUnknown {
		t.Fatalf("屏蔽过期后 = %q，期望 %q（否则模型永久无法恢复）", got, StatusUnknown)
	}

	// 单账号同时有成功记录与未过期屏蔽：以 blocked 为准，
	// 与 ModelMatrix 的选号逻辑保持一致（屏蔽期内选号本来就会跳过它）。
	a.ModelBlocked["Mixed"] = time.Now().Add(time.Hour)
	a.ModelOK["Mixed"] = time.Now()
	if got := p.ModelStatus("Mixed"); got != StatusBlocked {
		t.Fatalf("屏蔽期内 = %q，期望 %q（须与 ModelMatrix 一致）", got, StatusBlocked)
	}
}

// 多账号时只要有一个可用就是 available：一个号被 403 不代表整池不可用。
func TestModelStatusMultiAccount(t *testing.T) {
	p := New(Config{}, "")
	a1, err := p.Add("stkp-key-one", "one", nil, nil, nil)
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	a2, err := p.Add("stkp-key-two", "two", nil, nil, nil)
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	a1.ModelBlocked["M"] = time.Now().Add(time.Hour)
	a2.ModelOK["M"] = time.Now()
	if got := p.ModelStatus("M"); got != StatusAvailable {
		t.Fatalf("一个号屏蔽、另一个号可用 = %q，期望 %q", got, StatusAvailable)
	}
}
