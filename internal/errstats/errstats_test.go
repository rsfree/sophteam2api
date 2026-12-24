package errstats

import (
	"strings"
	"testing"
	"time"
)

func TestNormalizeMessageCollapsesIDsAndWhitespace(t *testing.T) {
	cases := []struct{ in, want string }{
		{"  req-0123456789abcdef  failed ", "<id> failed"},
		{"job 0123456789abcdef12 timeout", "job <id> timeout"},
		{"engine exit: exit status 1\nstderr: /tmp/sophteam-code-abc123/config boom", "engine exit: exit status 1 stderr: /tmp/sophteam-tmp/config boom"},
	}
	for _, c := range cases {
		if got := NormalizeMessage(c.in); got != c.want {
			t.Errorf("NormalizeMessage(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	// 超长信息截断到 maxMessageLen 且带省略号。
	long := strings.Repeat("错", maxMessageLen+10)
	got := NormalizeMessage(long)
	if r := []rune(got); len(r) != maxMessageLen+1 || !strings.HasSuffix(got, "…") {
		t.Errorf("truncate len=%d suffix=%q", len(r), got[len(got)-3:])
	}
}

func TestRecordAggregatesByKeyAndHour(t *testing.T) {
	base := time.Date(2026, 12, 24, 10, 30, 0, 0, time.Local)
	cur := base
	r := New()
	r.now = func() time.Time { return cur }
	// 同一错误两次（不同时间），应按小时分桶、聚合成一条。
	r.Record(Event{Time: base, Source: SourceUpstream, Kind: "engine_error", BizCode: 500, Model: "GLM-5.3", Message: "boom req-aaaaaaaaaaaa"})
	r.Record(Event{Time: base.Add(20 * time.Minute), Source: SourceUpstream, Kind: "engine_error", BizCode: 500, Model: "GLM-5.3", Message: "boom req-bbbbbbbbbbbb   "})
	// 另一小时另一类错误。
	r.Record(Event{Time: base.Add(2 * time.Hour), Source: SourceStream, Kind: "stream_interrupted", Model: "Qwen3.8-Flash", Message: "eof"})
	// 本地错误（无上游）。
	r.Record(Event{Time: base, Source: SourceLocal, Kind: "pool", Model: "GLM-5.3", Message: "Code 池无可用账号"})

	cur = base.Add(2 * time.Hour)
	snap := r.Snapshot(24)
	if snap.WindowHours != 24 || len(snap.Entries) != 3 || snap.Total != 4 {
		t.Fatalf("snapshot = %+v", snap)
	}
	if len(snap.Entries[0].Hourly) != 24 {
		t.Fatalf("hourly len = %d", len(snap.Entries[0].Hourly))
	}
	// 次数降序：同为 2 的排前；再按 source 字典序 stream < upstream？实际排序见 sort：Count 降序。
	for _, e := range snap.Entries {
		if e.Count == 2 && e.Message != "boom <id>" {
			t.Errorf("message 未归一化: %q", e.Message)
		}
	}
	// 小时窗口：hours=1 只统计当前小时（base+2h 是「当前小时」=12 点，10 点不在 12 点的 1 小时窗内）。
	snap1 := r.Snapshot(1)
	if snap1.Total != 1 || len(snap1.Entries) != 1 || snap1.Entries[0].Count != 1 {
		t.Fatalf("hours=1 snapshot = %+v", snap1)
	}
	// hours 越界 / 缺省按 24。
	if r.Snapshot(999).WindowHours != MaxWindowHours || r.Snapshot(0).WindowHours != MaxWindowHours {
		t.Fatal("hours 越界应钳到 24")
	}
}

func TestRecordClientDualFormAndDedup(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.Local)
	r := New()
	r.now = func() time.Time { return now }
	up := &UpstreamRaw{Source: SourceUpstream, Kind: "engine_error", BizCode: 500, Message: "boom req-0123456789abcdef"}
	r.RecordClient(ClientEvent{Status: 502, Form: FormHTTP, Type: "api_error", Code: "invalid_upstream_response",
		Model: "GLM-5.3", Message: "The upstream returned an invalid response.", Hint: "冷却至 12:30:00", Upstream: up})
	// 同一客户端错误，hint 变了（时间不同）不应拆行；requestId 归一化后同键。
	up2 := &UpstreamRaw{Source: SourceUpstream, Kind: "engine_error", BizCode: 500, Message: "boom req-fedcba9876543210"}
	r.RecordClient(ClientEvent{Status: 502, Form: FormHTTP, Type: "api_error", Code: "invalid_upstream_response",
		Model: "GLM-5.3", Message: "The upstream returned an invalid response.", Hint: "冷却至 12:31:00", Upstream: up2})
	// 本地前置错误：无上游形态。
	r.RecordClient(ClientEvent{Status: 400, Form: FormHTTP, Type: "invalid_request_error", Code: "invalid_request",
		Model: "GLM-5.3", Message: "The request is invalid. Check the request parameters."})
	// SSE 错误帧（HTTP 200 形态）。
	r.RecordClient(ClientEvent{Status: 200, Form: FormSSEErrorFrame, Type: "api_error", Code: "stream_interrupted",
		Model: "Qwen3.8-Flash", Message: "The upstream returned an invalid response.",
		Upstream: &UpstreamRaw{Source: SourceStream, Kind: "stream_interrupted", Message: "eof"}})

	snap := r.Snapshot(6)
	if snap.ClientTotal != 4 || len(snap.ClientEntries) != 3 {
		t.Fatalf("client snapshot = %+v", snap)
	}
	top := snap.ClientEntries[0]
	if top.Count != 2 || top.Status != 502 || top.Code != "invalid_upstream_response" || top.Upstream == nil ||
		top.Upstream.BizCode != 500 || top.Hint != "冷却至 12:30:00" || top.Upstream.Message != "boom <id>" {
		t.Fatalf("top client entry = %+v", top)
	}
	var local, sse *ClientEntry
	for i := range snap.ClientEntries {
		switch snap.ClientEntries[i].Form {
		case FormHTTP:
			if snap.ClientEntries[i].Status == 400 {
				local = &snap.ClientEntries[i]
			}
		case FormSSEErrorFrame:
			sse = &snap.ClientEntries[i]
		}
	}
	if local == nil || local.Upstream != nil {
		t.Fatalf("本地错误应无上游形态: %+v", local)
	}
	if sse == nil || sse.Status != 200 || sse.Upstream == nil || sse.Upstream.Source != SourceStream {
		t.Fatalf("SSE 错误帧形态不对: %+v", sse)
	}
}

func TestRecordNilSafeAndOverflow(t *testing.T) {
	var nilRec *Recorder
	nilRec.Record(Event{Message: "x"})
	nilRec.RecordClient(ClientEvent{Status: 500})
	if s := nilRec.Snapshot(24); len(s.Entries) != 0 || len(s.ClientEntries) != 0 || s.WindowHours != 24 {
		t.Fatalf("nil snapshot = %+v", s)
	}
	r := New()
	for i := 0; i < maxEntries+10; i++ {
		r.Record(Event{Kind: "k", Message: string(rune('a'+i%26)) + strings.Repeat("x", i)})
		r.RecordClient(ClientEvent{Status: 500, Code: "c", Message: strings.Repeat("y", i)})
	}
	snap := r.Snapshot(24)
	// 上限内的唯一键各占一行 + 溢出桶一行（额外 +1）。
	if len(snap.Entries) != maxEntries+1 || len(snap.ClientEntries) != maxEntries+1 {
		t.Fatalf("溢出桶未生效: entries=%d clients=%d", len(snap.Entries), len(snap.ClientEntries))
	}
	found := false
	for _, e := range snap.Entries {
		if e.Source == "other" && e.Message == "其他错误（超出聚合上限）" {
			found = true
		}
	}
	if !found {
		t.Fatal("缺少上游溢出桶")
	}
	found = false
	for _, e := range snap.ClientEntries {
		if e.Message == "其他错误（超出聚合上限）" {
			found = true
		}
	}
	if !found {
		t.Fatal("缺少客户端溢出桶")
	}
}
