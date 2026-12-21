package api

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
)

func localImageClient(t *testing.T, srv *httptest.Server) *http.Client {
	t.Helper()
	return newImageHTTPClient(func(_ context.Context, network, host string) ([]netip.Addr, error) {
		if host != "images.example" {
			return nil, fmt.Errorf("unexpected lookup")
		}
		return []netip.Addr{netip.MustParseAddr("203.0.113.7")}, nil
	}, func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != "203.0.113.7:80" {
			t.Errorf("拨号未绑定到已校验的 IP，得到 %q", addr)
			return nil, fmt.Errorf("unexpected address")
		}
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	})
}

func TestImageRejectsPrivateResolutionAndRedirects(t *testing.T) {
	for _, ip := range []string{"127.0.0.1", "::1", "0.0.0.0", "::ffff:192.168.1.2", "fe80::1", "fc00::1", "10.0.0.1", "169.254.169.254", "100.100.100.200", "168.63.129.16", "64:ff9b::a00:1", "224.0.0.1"} {
		if publicImageIP(netip.MustParseAddr(ip)) {
			t.Errorf("未拒绝 %s", ip)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/literal":
			http.Redirect(w, r, "http://127.0.0.1/private", 302)
		case "/domain":
			http.Redirect(w, r, "http://private.example/private", 302)
		default:
			http.Redirect(w, r, "http://images.example/private", 302)
		}
	}))
	defer srv.Close()
	for _, path := range []string{"literal", "domain", "rebind", "mixed"} {
		t.Run(path, func(t *testing.T) {
			var lookups, dials atomic.Int32
			c := newImageHTTPClient(func(_ context.Context, _, host string) ([]netip.Addr, error) {
				first := lookups.Add(1) == 1
				public := netip.MustParseAddr("203.0.113.5")
				private := netip.MustParseAddr("10.0.0.2")
				if path == "mixed" {
					return []netip.Addr{public, private}, nil
				}
				if !first {
					return []netip.Addr{private}, nil
				}
				return []netip.Addr{public}, nil
			}, func(ctx context.Context, network, addr string) (net.Conn, error) {
				if dials.Add(1) != 1 || addr != "203.0.113.5:80" {
					return nil, fmt.Errorf("unexpected dial")
				}
				return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
			})
			if _, ok := fetchImage(c, "http://images.example/"+path); ok {
				t.Fatal("不应成功")
			}
			wantDial, wantLookup := int32(1), int32(2)
			if path == "mixed" {
				wantDial = 0
			}
			if path == "literal" || path == "mixed" {
				wantLookup = 1
			}
			if dials.Load() != wantDial || lookups.Load() != wantLookup {
				t.Fatalf("解析 %d 次，拨号 %d 次", lookups.Load(), dials.Load())
			}
		})
	}
}

func TestChatStreamStopsAtEarliestMatch(t *testing.T) {
	for _, tc := range []struct {
		name         string
		parts, stops []string
		want         string
		cut          bool
	}{
		{"single", []string{"abcdEND rest", "more"}, []string{"END"}, "abcd", true},
		{"cross", []string{"前文终", "止", "符尾部", "更多"}, []string{"终止符"}, "前文", true},
		{"earliest", []string{"abcFIRST a LAST"}, []string{"LAST", "FIRST"}, "abc", true},
		{"overlap", []string{"abXYZ", "W tail"}, []string{"Y", "XYZW"}, "ab", true},
		{"tail", []string{"no", "EN"}, []string{"END"}, "noEN", false},
		{"empty", []string{"END", "secret tail"}, []string{"END"}, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			limits := outputLimits{Stops: tc.stops}
			if got, cut := limits.truncate(strings.Join(tc.parts, "")); got != tc.want || cut != tc.cut {
				t.Fatalf("非流式 %q %t", got, cut)
			}
			events := make(chan []byte, len(tc.parts)+1)
			for _, part := range tc.parts {
				events <- fmt.Appendf(nil, `{"type":"assistant","message":{"content":[{"type":"text","text":%q}]}}`, part)
			}
			events <- []byte(`{"type":"result","usage":{"input_tokens":10,"output_tokens":900},"total_credits":2}`)
			close(events)
			errs := make(chan error)
			close(errs)
			rec := httptest.NewRecorder()
			meta := (&Server{}).chatStream(rec, httptest.NewRequest("POST", "/", nil), "model", "model", limits, events, errs)
			var got, finish string
			ct := -1
			for _, line := range strings.Split(rec.Body.String(), "\n") {
				data, ok := strings.CutPrefix(line, "data: ")
				if !ok || data == "[DONE]" {
					continue
				}
				var frame struct {
					Choices []struct {
						Delta  struct{ Content string }
						Finish string `json:"finish_reason"`
					}
					Usage *struct {
						Output int `json:"completion_tokens"`
					}
				}
				if err := json.Unmarshal([]byte(data), &frame); err != nil {
					t.Fatal(err)
				}
				if frame.Usage != nil {
					if finish == "" {
						t.Fatal("usage 早于 finish")
					}
					ct = frame.Usage.Output
				}
				for _, choice := range frame.Choices {
					got += choice.Delta.Content
					if choice.Finish != "" {
						finish = choice.Finish
					}
				}
			}
			wantTokens := 900
			if tc.cut {
				wantTokens = estimateCompletion(tc.want)
			}
			if got != tc.want || finish != finishReason(tc.cut) || ct != wantTokens || meta.OutputTokens != 900 || meta.Credits != 2 || !strings.HasSuffix(rec.Body.String(), "data: [DONE]\n\n") {
				t.Fatalf("SSE %s, 元数据 %+v", rec.Body.String(), meta)
			}
		})
	}
}

func TestLimitOverflowAndDisabledThinking(t *testing.T) {
	for _, n := range []int{math.MaxInt, math.MaxInt/2 + 1, 0, -1} {
		for _, req := range []chatRequest{{MaxTokens: &n}, {MaxCompletionTokens: &n}} {
			l := parseOutputLimits(&req)
			if n > 0 && l.MaxRunes != math.MaxInt/2*2 || n <= 0 && l.MaxRunes != 0 {
				t.Fatalf("%d -> %d", n, l.MaxRunes)
			}
		}
	}
	effort := "high"
	for _, think := range []string{`{"type":"disabled","budget_tokens":2048}`, `{"type":"disabled","budget":999999}`} {
		spec, err := parseThink(&chatRequest{Thinking: json.RawMessage(think), ReasoningEffort: &effort})
		if err != nil || spec != (thinkSpec{Mode: "disabled"}) {
			t.Fatalf("disabled %+v %v", spec, err)
		}
	}
}

func TestUsageFallbackPerSide(t *testing.T) {
	ev := parseEngine([]byte(`{"type":"result","modelUsage":{"m":{}},"usage":{"input_tokens":11,"output_tokens":7,"cache_read_input_tokens":5}}`))[0]
	if ev.InputTokens != 11 || ev.OutputTokens != 7 || ev.CacheReadTokens != 5 {
		t.Fatalf("顶层 usage 被遮蔽 %+v", ev)
	}
	for _, tc := range []struct {
		meta           engineMeta
		in, out, cache int
	}{
		{engineMeta{InputTokens: 70}, 70, 2, 0},
		{engineMeta{OutputTokens: 33, Ratio: .05, CacheReadTokens: 4}, 50, 33, 4},
		{engineMeta{InputTokens: 8, CacheReadTokens: 20}, 8, 2, 8},
		{engineMeta{OutputTokens: 9, CacheReadTokens: 12}, 12, 9, 12},
	} {
		u := usageMap(tc.meta, "abcdefgh", 1000)
		if u["prompt_tokens"] != tc.in || u["completion_tokens"] != tc.out || u["total_tokens"] != tc.in+tc.out {
			t.Fatalf("usage %v", u)
		}
		if tc.cache > 0 && u["prompt_tokens_details"].(map[string]any)["cached_tokens"] != tc.cache {
			t.Fatalf("cached %v", u)
		}
	}
}

func TestToolChoiceAndSchemaValidation(t *testing.T) {
	if toolChoiceNone(json.RawMessage(`{"function":{"name":"none"}}`)) || !toolChoiceNone(json.RawMessage(`"n\u006fne"`)) {
		t.Fatal("tool_choice 必须按字符串解析")
	}
	for _, raw := range []string{`[{"name":"x","type":"other"}]`, `[{"name":"x","type":null}]`, `[{"name":"x","parameters":[]}]`, `[{"function":{"name":"x","parameters":false}}]`, `[{"name":"x","parameters":null}]`} {
		if _, err := parseTools(json.RawMessage(raw)); err == nil {
			t.Errorf("应拒绝 %s", raw)
		}
	}
}
