package codepool

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rsfree/sophteam2api/internal/sat"
)

type usageProv struct {
	fakeProv
	query func(context.Context) (map[string]any, error)
}

func (s *usageProv) Usage(ctx context.Context) (map[string]any, error) { return s.query(ctx) }

func TestUsageBoundedAndCached(t *testing.T) {
	const n = 3 * usageParallel
	p := New("", satZeroTpl(), nil, "")
	started, release := make(chan struct{}, n), make(chan struct{})
	var calls, active atomic.Int32
	for i := range n {
		s := &usageProv{fakeProv: fakeProv{logged: true}, query: func(ctx context.Context) (map[string]any, error) {
			calls.Add(1)
			if active.Add(1) > usageParallel {
				t.Error("超过池并发上限")
			}
			defer active.Add(-1)
			started <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			if i == 0 {
				return nil, errors.New("bad token")
			}
			return map[string]any{"dailyUsed": float64(i), "monthlyLimit": int64(3000)}, nil
		}}
		if _, err := p.Add("test", s); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := p.Add("offline", &usageProv{query: func(context.Context) (map[string]any, error) {
		t.Error("不应查询未登录账号")
		return nil, nil
	}}); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 2)
	for range 2 {
		go func() { done <- p.RefreshUsage(t.Context()) }()
	}
	for range usageParallel {
		select {
		case <-started:
		case <-time.After(time.Second):
			close(release)
			t.Fatal("用量未并行拉取")
		}
	}
	if rows := p.List(); rows[0].UsageAt != "" {
		t.Error("在途查询不应阻塞列表或提前写缓存")
	}
	close(release)
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	rows := p.List()
	if calls.Load() != n || rows[0].QuotaError != "bad token" || rows[1].DailyUsed != 1 || rows[1].MonthlyLimit != 3000 || rows[n].UsageAt != "" {
		t.Fatalf("并发请求应合并且错误隔离，调用 %d 次，首两行 %+v", calls.Load(), rows[:2])
	}
	p.accounts[1].usage.at = time.Now().Add(-usageTTL)
	if err := p.RefreshUsage(t.Context()); err != nil || calls.Load() != n+1 {
		t.Fatalf("应只更新过期的账号，调用 %d 次，err=%v", calls.Load(), err)
	}
}

func TestUsageCancellation(t *testing.T) {
	started := make(chan struct{})
	s := &usageProv{fakeProv: fakeProv{logged: true}, query: func(ctx context.Context) (map[string]any, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	p := New("", satZeroTpl(), s, "test")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- p.RefreshUsage(ctx) }()
	<-started
	waitCtx, stop := context.WithCancel(t.Context())
	stop()
	if err := p.RefreshUsage(waitCtx); err != context.Canceled {
		t.Errorf("等待中的请求未及时退出 %v", err)
	}
	cancel()
	if err := <-done; err != context.Canceled || p.List()[0].UsageAt != "" {
		t.Fatalf("取消不应污染缓存 %v", err)
	}
}

func TestUsageReauthorization(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	s := &usageProv{fakeProv: fakeProv{logged: true}, query: func(context.Context) (map[string]any, error) {
		close(started)
		<-release
		return map[string]any{"dailyUsed": 7}, nil
	}}
	p := New("", satZeroTpl(), s, "primary")
	done := make(chan error, 1)
	go func() { done <- p.RefreshUsage(t.Context()) }()
	<-started
	p.InvalidatePrimaryUsage()
	close(release)
	if err := <-done; err != nil || p.List()[0].UsageAt != "" {
		t.Fatalf("重新授权后复用了旧凭证的查询结果，err=%v", err)
	}
}

func TestRemoveDuringUsageRefresh(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/open-apis/sophcode-cli/auth/refresh" {
			close(started)
			<-release
			_, _ = w.Write([]byte(`{"access_token":"new","refresh_token":"rotated","expires_in":3600}`))
			return
		}
		_, _ = w.Write([]byte(`{"usage":{"dailyUsed":7}}`))
	}))
	defer up.Close()
	dir := t.TempDir()
	p := New(dir, sat.Config{APIBase: up.URL}, nil, "")
	v, err := p.AddNew("temp", func(s *sat.Service) error {
		return s.ImportDeviceTokens("access", "refresh", time.Now().Add(-time.Minute))
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- p.RefreshUsage(t.Context()) }()
	<-started
	removed := p.Remove(v.ID)
	close(release)
	if err := <-done; err != nil || !removed {
		t.Fatalf("删除结果 %v，查询错误 %v", removed, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "code-"+v.ID+".json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("在途续期重新创建了已删除账号的凭证文件")
	}
}
