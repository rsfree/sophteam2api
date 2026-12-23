package reqlog

import (
	"testing"
	"time"
)

func TestAddAndRecentNewestFirst(t *testing.T) {
	l := New(3) // 环形缓冲，只留 3 条
	base := time.Now()
	for i := 0; i < 5; i++ {
		l.Add(Entry{At: base.Add(time.Duration(i) * time.Second), Model: "M", Status: 200})
	}
	got := l.Recent(0, Filter{})
	if len(got) != 3 {
		t.Fatalf("保留条数 = %d，期望 3（环形上限）", len(got))
	}
	// 最新在前
	if !got[0].At.After(got[1].At) || !got[1].At.After(got[2].At) {
		t.Fatal("明细应按时间倒序")
	}
}

func TestFilter(t *testing.T) {
	l := New(10)
	l.Add(Entry{Model: "A", AccountID: "acc1", Status: 200})
	l.Add(Entry{Model: "A", AccountID: "acc2", Status: 403, Error: "denied"})
	l.Add(Entry{Model: "B", AccountID: "acc1", Status: 200})

	if got := l.Recent(0, Filter{Model: "A"}); len(got) != 2 {
		t.Fatalf("按模型过滤 = %d，期望 2", len(got))
	}
	if got := l.Recent(0, Filter{AccountID: "acc1"}); len(got) != 2 {
		t.Fatalf("按账号过滤 = %d，期望 2", len(got))
	}
	if got := l.Recent(0, Filter{OnlyError: true}); len(got) != 1 || got[0].Status != 403 {
		t.Fatalf("只看错误 = %+v", got)
	}
	if got := l.Recent(1, Filter{}); len(got) != 1 {
		t.Fatalf("limit 未生效: %d", len(got))
	}
}

func TestStatsPersistBeyondRing(t *testing.T) {
	l := New(2) // 缓冲只留 2 条，但累计统计必须完整
	for i := 0; i < 10; i++ {
		st := 200
		if i%5 == 0 {
			st = 500
		}
		l.Add(Entry{Model: "M", AccountID: "a", Status: st, PromptTokens: 1, OutputTokens: 2})
	}
	s := l.Stats()
	if s.Total != 10 {
		t.Fatalf("Total = %d，期望 10（聚合不受环形覆盖影响）", s.Total)
	}
	if s.OK != 8 || s.Failed != 2 {
		t.Fatalf("ok/failed = %d/%d，期望 8/2", s.OK, s.Failed)
	}
	if s.Tokens != 30 {
		t.Fatalf("Tokens = %d，期望 30", s.Tokens)
	}
	if s.ByModel["M"] != 10 || s.ModelTokens["M"] != 30 {
		t.Fatalf("按模型聚合异常: %+v / %+v", s.ByModel, s.ModelTokens)
	}
	if s.ByStatus[500] != 2 {
		t.Fatalf("按状态聚合异常: %+v", s.ByStatus)
	}
}

func TestTopModelsOrdering(t *testing.T) {
	l := New(20)
	l.Add(Entry{Model: "rare", Status: 200})
	for i := 0; i < 3; i++ {
		l.Add(Entry{Model: "hot", Status: 200})
	}
	top := l.Stats().TopModels(1)
	if len(top) != 1 || top[0] != "hot" {
		t.Fatalf("TopModels(1) = %v，期望 [hot]", top)
	}
}

func TestChannelFilterAndStats(t *testing.T) {
	l := New(10)
	l.Add(Entry{Channel: ChannelV1, Model: "GLM-5.2", Status: 200})
	l.Add(Entry{Channel: ChannelCode, Model: "auto", Status: 200})
	l.Add(Entry{Channel: ChannelSAT, Model: "auto", Status: 503})
	// 旧记录缺 channel 字段时按 v1 处理
	l.Add(Entry{Model: "old", Status: 200})

	st := l.Stats()
	if st.ByChannel[ChannelV1] != 2 || st.ByChannel[ChannelCode] != 1 || st.ByChannel[ChannelSAT] != 1 {
		t.Fatalf("by_channel 不对: %+v", st.ByChannel)
	}
	if got := l.Recent(0, Filter{Channel: ChannelCode}); len(got) != 1 || got[0].Model != "auto" || got[0].Channel != ChannelCode {
		t.Fatalf("按 channel 过滤不对: %+v", got)
	}
	if got := l.Recent(0, Filter{Channel: ChannelV1}); len(got) != 2 {
		t.Fatalf("v1 应含旧记录，得到 %d 条", len(got))
	}
	if got := l.Recent(0, Filter{}); len(got) != 4 {
		t.Fatalf("不传 channel 应返回全部，得到 %d", len(got))
	}
}

func TestCreditsAccumulate(t *testing.T) {
	l := New(5)
	l.Add(Entry{Channel: ChannelCode, Model: "auto", Status: 200, Credits: 0.2})
	l.Add(Entry{Channel: ChannelCode, Model: "auto", Status: 200, Credits: 0.05})
	l.Add(Entry{Channel: ChannelV1, Model: "GLM-5.2", Status: 200})
	st := l.Stats()
	if st.Credits < 0.249 || st.Credits > 0.251 {
		t.Fatalf("credits 累加不对: %v", st.Credits)
	}
	if got := l.Recent(1, Filter{Channel: ChannelCode}); len(got) != 1 || got[0].Credits != 0.05 {
		t.Fatalf("明细 credits 不对: %+v", got)
	}
}

func TestCachedTokensAccumulate(t *testing.T) {
	l := New(5)
	l.Add(Entry{Channel: ChannelCode, Model: "Qwen3.8-Flash", Status: 200, PromptTokens: 100, OutputTokens: 10, CachedTokens: 80})
	l.Add(Entry{Channel: ChannelV1, Model: "GLM-5.2", Status: 200, PromptTokens: 50, OutputTokens: 5, CachedTokens: 20})
	st := l.Stats()
	if st.PromptTokens != 150 || st.CachedTokens != 100 {
		t.Fatalf("缓存累计不对: %+v", st)
	}
	got := l.Recent(1, Filter{Channel: ChannelCode})[0]
	if got.CachedTokens != 80 {
		t.Fatalf("明细 cached_tokens 不对: %+v", got)
	}
}
