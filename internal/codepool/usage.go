package codepool

import (
	"context"
	"sync"
	"time"
)

const (
	usageParallel = 8
	usageTTL      = time.Minute
	usageTimeout  = 3 * time.Second
)

type usageProvider interface {
	Usage(context.Context) (map[string]any, error)
}

type usageSnapshot struct {
	at                        time.Time
	dailyUsed, dailyLimit     int
	monthlyUsed, monthlyLimit int
	err                       string
}

// InvalidatePrimaryUsage 主账号可以原地重新授权，旧凭证的在途查询只能写回旧快照。
func (p *Pool) InvalidatePrimaryUsage() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.accounts) > 0 && p.accounts[0].Primary {
		p.accounts[0].usage = nil
	}
}

// RefreshUsage 仅由面板显式触发。多客户端共用并发上限，排队后重查缓存，
// 单号失败也缓存一个周期，避免上游异常时反复刷新整池。
func (p *Pool) RefreshUsage(ctx context.Context) error {
	select {
	case p.usageGate <- struct{}{}:
		defer func() { <-p.usageGate }()
	case <-ctx.Done():
		return ctx.Err()
	}
	p.mu.Lock()
	now := time.Now()
	type job struct {
		provider usageProvider
		dest     *usageSnapshot
	}
	jobs := make(chan job, len(p.accounts))
	for _, a := range p.accounts {
		if a.usage != nil && now.Sub(a.usage.at) < usageTTL {
			continue
		}
		if up, ok := a.svc.(usageProvider); ok && a.svc.LoggedIn() {
			if a.usage == nil {
				a.usage = &usageSnapshot{}
			}
			jobs <- job{up, a.usage}
		}
	}
	close(jobs)
	p.mu.Unlock()

	var wg sync.WaitGroup
	for range min(usageParallel, len(jobs)) {
		wg.Go(func() {
			for j := range jobs {
				if ctx.Err() != nil {
					return
				}
				callCtx, cancel := context.WithTimeout(ctx, usageTimeout)
				u, err := j.provider.Usage(callCtx)
				cancel()
				if ctx.Err() != nil {
					return
				}
				snapshot := usageSnapshot{at: time.Now()}
				if err != nil {
					snapshot.err = err.Error()
				} else {
					snapshot.dailyUsed, snapshot.dailyLimit = anyInt(u["dailyUsed"]), anyInt(u["dailyLimit"])
					snapshot.monthlyUsed, snapshot.monthlyLimit = anyInt(u["monthlyUsed"]), anyInt(u["monthlyLimit"])
				}
				p.mu.Lock()
				*j.dest = snapshot
				p.mu.Unlock()
			}
		})
	}
	wg.Wait()
	return ctx.Err()
}
