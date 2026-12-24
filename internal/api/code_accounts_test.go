package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rsfree/sophteam2api/internal/codepool"
	"github.com/rsfree/sophteam2api/internal/sat"
)

type usageSAT struct {
	fakeSAT
	calls atomic.Int32
}

func (p *usageSAT) Usage(context.Context) (map[string]any, error) {
	p.calls.Add(1)
	return map[string]any{"dailyUsed": 7, "dailyLimit": 200, "monthlyUsed": 10, "monthlyLimit": 3000}, nil
}

func accountsMux(pool *codepool.Pool) *http.ServeMux {
	s := &Server{AdminKey: "sk-change-me", CodePool: pool}
	mux := http.NewServeMux()
	s.Register(mux)
	return mux
}

func accountRequest(mux *http.ServeMux, method, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	req.Header.Set("Authorization", "Bearer sk-change-me")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func TestAccountsLocalOnly(t *testing.T) {
	prov := &usageSAT{fakeSAT: fakeSAT{logged: true}}
	pool := codepool.New("", sat.Config{}, nil, "")
	for range 104 {
		if _, err := pool.Add("test", prov); err != nil {
			t.Fatal(err)
		}
	}
	mux := accountsMux(pool)
	start := time.Now()
	rec := accountRequest(mux, "GET", "/panel/api/code/accounts")
	t.Logf("104 个账号，列表耗时 %v，Usage 调用 %d 次", time.Since(start), prov.calls.Load())
	if rec.Code != 200 || prov.calls.Load() != 0 {
		t.Fatalf("列表 HTTP %d，Usage 调用 %d 次", rec.Code, prov.calls.Load())
	}
	var data struct {
		Accounts []map[string]any          `json:"accounts"`
		Stats    struct{ Window []string } `json:"stats"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &data); err != nil || len(data.Accounts) != 104 {
		t.Fatalf("账号数 %d，err=%v", len(data.Accounts), err)
	}
	a := data.Accounts[0]
	for _, k := range []string{"daily_used", "daily_limit", "monthly_used", "monthly_limit"} {
		if a[k] != float64(0) {
			t.Fatalf("未查询时 %s 应保留为 0，实际 %v", k, a[k])
		}
	}
	if a["in_window"] != true || a["window_rank"] != float64(1) || len(data.Stats.Window) != 1 || data.Stats.Window[0] != a["id"] {
		t.Fatalf("窗口与列表不一致 %v %v", data.Stats.Window, a)
	}
}

func TestUsageAdminAndCache(t *testing.T) {
	prov := &usageSAT{fakeSAT: fakeSAT{logged: true}}
	mux := accountsMux(codepool.New("", sat.Config{}, prov, "test"))
	for _, prefix := range []string{"/panel/api", "/admin"} {
		path := prefix + "/code/accounts/usage"
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("POST", path, nil))
		if rec.Code != 401 || (prefix == "/panel/api" && prov.calls.Load() != 0) {
			t.Fatalf("未鉴权 HTTP %d，Usage 调用 %d 次", rec.Code, prov.calls.Load())
		}
		for _, r := range []*httptest.ResponseRecorder{accountRequest(mux, "POST", path), accountRequest(mux, "GET", prefix+"/code/accounts")} {
			var data struct{ Accounts []codepool.View }
			if err := json.Unmarshal(r.Body.Bytes(), &data); r.Code != 200 || err != nil || len(data.Accounts) != 1 {
				t.Fatalf("HTTP %d %s", r.Code, r.Body.String())
			}
			a := data.Accounts[0]
			if a.DailyUsed != 7 || a.DailyLimit != 200 || a.MonthlyUsed != 10 || a.MonthlyLimit != 3000 || a.UsageAt == "" || prov.calls.Load() != 1 {
				t.Fatalf("用量或缓存异常 %+v，调用 %d 次", a, prov.calls.Load())
			}
		}
	}
}

func TestAccountsDuringTokenRotation(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/open-apis/sophcode-cli/auth/refresh" {
			t.Errorf("意外请求 %s", r.URL.Path)
			return
		}
		close(started)
		<-release
		_, _ = w.Write([]byte(`{"access_token":"new","refresh_token":"rotated","expires_in":3600}`))
	}))
	defer up.Close()
	svc := sat.New(sat.Config{APIBase: up.URL, StatePath: filepath.Join(t.TempDir(), "sat.json")})
	if err := svc.ImportDeviceTokens("old", "refresh", time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	mux := accountsMux(codepool.New("", sat.Config{}, svc, "test"))
	done := make(chan error, 1)
	go func() { done <- svc.Refresh(t.Context()) }()
	defer func() {
		close(release)
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("未开始续期")
	}
	status := make(chan int, 1)
	go func() { status <- accountRequest(mux, "GET", "/panel/api/code/accounts").Code }()
	select {
	case code := <-status:
		if code != 200 {
			t.Fatalf("HTTP %d", code)
		}
	case <-time.After(time.Second):
		t.Error("账号列表被上游续期阻塞")
	}
}
