package api

// 官网 Web 会话保活 + 额度快照自动刷新。
//
// 背景：面板「额度 / 预付余额」来自 Web 会话快照（quota_at），只有点「补额度」才更新，
// 依赖人工登录去刷不现实。官网 Web 会话自带 refreshToken（POST /api/sys/login/refresh，
// 一次性轮换），所以把含 refreshToken 的会话存在账号上，后台定时：
//  1. 用 refreshToken 换新 accessToken（旧 refreshToken 立即失效，新值立刻写回并落盘）；
//  2. 拿新 accessToken 查一次余额（quotaFromWebSession）→ SetQuota 更新快照。
//
// 只刷调度窗口内的账号（窗口外不接流量、余额不变，等入窗后下一轮自动补上），
// 请求量与窗口大小（batch）相当：batch=2 时每轮 2 次 refresh + 2×3 次余额查询。
//
// 注意：这与 Code 池自身的保活（codepool.KeepAliveOnce，用 code 凭证的 refresh_token
// 走 /auth/refresh 续 SAT 租约）是两套凭证、两条链路，互不影响。

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/rsfree/sophteam2api/internal/onboard"
)

const (
	// webRefreshTimeout 单个账号刷新 / 查余额的超时。
	webRefreshTimeout = 25 * time.Second
)

// StartWebQuotaRefresh 启动后台循环（interval<=0 不启动；只刷窗口内、有 refreshToken 的账号）。
func (s *Server) StartWebQuotaRefresh(ctx context.Context, interval time.Duration) {
	if interval <= 0 || s.CodePool == nil || s.Onboard == nil {
		return
	}
	go func() {
		s.WebQuotaRefreshOnce(ctx, interval)
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.WebQuotaRefreshOnce(ctx, interval)
			}
		}
	}()
}

// WebQuotaRefreshOnce 跑一轮：对窗口内到期的账号逐个刷新；返回刷新成功（并查到余额）的个数。
func (s *Server) WebQuotaRefreshOnce(ctx context.Context, interval time.Duration) int {
	if s.CodePool == nil || s.Onboard == nil {
		return 0
	}
	// 距上次成功刷新不足半个间隔的跳过（刚手动补过额度的不用马上再刷）。
	minAge := interval / 2
	targets := s.CodePool.WebRefreshTargets(minAge, time.Now())
	n := 0
	for _, t := range targets {
		if ctx.Err() != nil {
			break
		}
		if s.RefreshWebQuota(ctx, t.ID, t.Label) {
			n++
		}
	}
	return n
}

// RefreshWebQuota 刷新单个账号的 Web 会话与额度快照：
// refreshToken 换新 → 立刻写回并落盘 → 用新 accessToken 查余额写快照。
// 返回 true 表示本轮刷新成功且查到余额（任一失败返回 false，失败原因记到 web_error）。
func (s *Server) RefreshWebQuota(ctx context.Context, id, label string) bool {
	if s.CodePool == nil || s.Onboard == nil {
		return false
	}
	if label == "" {
		label = id
	}
	// 串行：refreshToken 一次性轮换，与手动「补额度」/ 并发 tick 同时刷新会互相作废。
	s.webRefreshMu.Lock()
	defer s.webRefreshMu.Unlock()
	ws, ok := s.CodePool.WebSession(id)
	if !ok || ws.RefreshToken == "" || ws.Disabled {
		return false
	}

	rctx, cancel := context.WithTimeout(ctx, webRefreshTimeout)
	sess, err := s.Onboard.Refresh(rctx, ws.RefreshToken)
	cancel()
	if err != nil {
		// 401/403（refreshToken 过期或被撤销）重试没有意义：标 disabled，等重新粘贴会话。
		dead := webAuthDead(err)
		s.CodePool.SetWebSessionError(id, err.Error(), dead)
		log.Printf("[webrefresh] %s(%s) 刷新 Web 会话失败（disabled=%v）: %v", label, id, dead, err)
		return false
	}
	ws.AccessToken = sess.AccessToken
	if sess.RefreshToken != "" {
		ws.RefreshToken = sess.RefreshToken
	}
	if !sess.Expires.IsZero() {
		ws.ExpiresAt = sess.Expires.Format(time.RFC3339)
	}
	ws.UpdatedAt = time.Now().Format(time.RFC3339)
	ws.Error = ""
	ws.ErrorAt = ""
	ws.Disabled = false
	// refreshToken 一次性轮换：新值必须立刻写回并落盘，否则旧值已失效、会话就废了。
	s.CodePool.SetWebSession(id, ws)

	qctx, cancel2 := context.WithTimeout(ctx, webRefreshTimeout)
	q, qerr := s.quotaFromWebSession(qctx, sess.AccessToken)
	cancel2()
	if qerr != nil {
		s.CodePool.SetWebSessionError(id, "刷新会话成功但查余额失败: "+qerr.Error(), false)
		log.Printf("[webrefresh] %s(%s) 刷新成功但查余额失败: %v", label, id, qerr)
		return false
	}
	s.CodePool.SetQuota(id, q)
	prepaid := 0.0
	if q.Prepaid != nil {
		prepaid = *q.Prepaid
	}
	log.Printf("[webrefresh] %s(%s) 已刷新 Web 会话并更新额度快照：余额 ¥%.2f 预付 ¥%.2f（赠金 ¥%.2f）",
		label, id, q.Balance, prepaid, q.Gift)
	return true
}

// webAuthDead 判断 refreshToken 是否已被上游拒绝（HTTP 401/403 或业务码含 unauthorized / token）。
// 这种失败重试没有意义，标记 disabled 等用户重新粘贴 Web 会话。
func webAuthDead(err error) bool {
	var ae *onboard.APIError
	if errors.As(err, &ae) {
		if ae.HTTPStatus == http.StatusUnauthorized || ae.HTTPStatus == http.StatusForbidden {
			return true
		}
		c := strings.ToLower(ae.Code)
		return strings.Contains(c, "unauthorized") || strings.Contains(c, "token") || strings.Contains(c, "login")
	}
	return false
}
