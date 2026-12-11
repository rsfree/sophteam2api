package proxy

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rsfree/sophteam2api/internal/pool"
)

// 假上游：先发一帧，停一会儿，再发剩余并结束。
// 用来暴露「roundTrip 提前 cancel 导致流被截断」这类问题——
// 响应小、一次性落在 TCP 缓冲里时是看不出来的。
func slowStreamUpstream(t *testing.T, head, tail string, gap time.Duration) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		f, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, head)
		if f != nil {
			f.Flush()
		}
		time.Sleep(gap)
		_, _ = io.WriteString(w, tail)
		if f != nil {
			f.Flush()
		}
	}))
}

func newProxyForTest(t *testing.T, upstream string) *Handler {
	t.Helper()
	p := pool.New(pool.Config{}, "")
	if _, err := p.Add("stkp-test", "test", nil, nil, nil); err != nil {
		t.Fatalf("pool.Add: %v", err)
	}
	return New(p, upstream, "", nil, 1, 5*time.Second)
}

// 流式响应必须完整转发：中途的停顿不能把 body 读断。
// 回归自 roundTrip 里 `defer cancel()` 在返回瞬间取消 context 的缺陷。
func TestStreamingSurvivesPause(t *testing.T) {
	head := "data: {\"n\":1}\n\n"
	tail := "data: {\"n\":2}\n\ndata: [DONE]\n\n"
	up := slowStreamUpstream(t, head, tail, 150*time.Millisecond)
	defer up.Close()

	h := newProxyForTest(t, up.URL)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"m","stream":true}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeV1(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, head) {
		t.Fatalf("首帧丢失: %q", body)
	}
	if !strings.Contains(body, tail) {
		t.Fatalf("尾部被截断（context 被提前取消）: %q", body)
	}
}

// 非流式在小响应下本来就正常，这里锁定「不能被误伤」。
func TestNonStreamStillWorks(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}]}`)
	}))
	defer up.Close()

	h := newProxyForTest(t, up.URL)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"m"}`))
	rec := httptest.NewRecorder()
	h.ServeV1(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"ok"`) {
		t.Fatalf("body = %q", rec.Body.String())
	}
}

// 多块大流（超过单次 8KB 读缓冲）也要完整。
func TestStreamingLargeBody(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 400; i++ {
		fmt.Fprintf(&b, "data: {\"i\":%d}\n\n", i)
	}
	payload := b.String() + "data: [DONE]\n\n"
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		f, _ := w.(http.Flusher)
		// 分两段发，中间停顿，确保跨越读缓冲边界
		half := len(payload) / 2
		_, _ = io.WriteString(w, payload[:half])
		if f != nil {
			f.Flush()
		}
		time.Sleep(80 * time.Millisecond)
		_, _ = io.WriteString(w, payload[half:])
		if f != nil {
			f.Flush()
		}
	}))
	defer up.Close()

	h := newProxyForTest(t, up.URL)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"m","stream":true}`))
	rec := httptest.NewRecorder()
	h.ServeV1(rec, req)

	got := rec.Body.String()
	if len(got) != len(payload) {
		t.Fatalf("字节数 = %d，期望 %d（被截断）", len(got), len(payload))
	}
	if !strings.Contains(got, "data: [DONE]") {
		t.Fatal("缺少 [DONE]")
	}
}
