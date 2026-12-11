// Package proxy 把下游的 OpenAI / Anthropic 请求转发到 SophNet 网关，
// 中间经过账号池选号、在途租约、错误记账与失败换号。
package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/rsfree/sophteam2api/internal/pool"
	"github.com/rsfree/sophteam2api/internal/upstream"
)

// Handler 网关主处理器。
type Handler struct {
	Pool      *pool.Pool
	Upstream  string // 例如 https://www.sophnet.com/api/open-apis
	LocalKey  string // 为空表示不校验
	Allowlist map[string]bool
	MaxRetry  int
	Timeout   time.Duration
	Client    *http.Client

	Requests       int64
	Retries        int64
	UpstreamErrors int64
}

// New 构造处理器。upstreamBase 可为完整端点或带 /v1 的 SDK 基址，内部统一归一化。
func New(p *pool.Pool, upstreamBase, localKey string, allowlist map[string]bool, maxRetry int, timeout time.Duration) *Handler {
	if maxRetry <= 0 {
		maxRetry = 3
	}
	return &Handler{
		Pool:      p,
		Upstream:  upstream.Normalize(upstreamBase),
		LocalKey:  localKey,
		Allowlist: allowlist,
		MaxRetry:  maxRetry,
		Timeout:   timeout,
		Client: &http.Client{
			Timeout: timeout,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

// 不应转发到上游的请求头
var dropRequestHeaders = map[string]bool{
	"host": true, "content-length": true, "authorization": true, "x-api-key": true,
	"connection": true, "accept-encoding": true, "transfer-encoding": true,
	"upgrade": true, "proxy-authorization": true,
}

// 不应回传给下游的响应头
var dropResponseHeaders = map[string]bool{
	"content-encoding": true, "content-length": true, "transfer-encoding": true,
	"connection": true, "keep-alive": true, "proxy-authenticate": true,
	"trailer": true, "upgrade": true,
}

// Authorized 校验下游密钥。
func (h *Handler) Authorized(r *http.Request) bool {
	if h.LocalKey == "" {
		return true
	}
	auth := r.Header.Get("Authorization")
	token := ""
	if len(auth) > 7 && strings.EqualFold(auth[:7], "bearer ") {
		token = strings.TrimSpace(auth[7:])
	}
	if token == "" {
		token = strings.TrimSpace(r.Header.Get("x-api-key"))
	}
	return token == h.LocalKey
}

// baseFor 返回该账号实际使用的上游基址：账号自带入口优先，否则全局默认。
// 两个门牌（api.sophnet.com / www.sophnet.com/api/open-apis）是同一 envoy 链路，
// 允许按号分流（例如部分号走独立入口便于统计或绕开单入口限流）。
func (h *Handler) baseFor(a *pool.Account) string {
	if a == nil {
		return h.Upstream
	}
	return a.Base(h.Upstream)
}

// ServeModels 代理 GET /v1/models，并附带号池实测矩阵。
func (h *Handler) ServeModels(w http.ResponseWriter, r *http.Request) {
	if !h.Authorized(r) {
		writeError(w, http.StatusUnauthorized, "invalid local api key", "invalid_api_key")
		return
	}
	acct := h.Pool.Pick("", map[string]bool{})
	if acct == nil {
		writeError(w, http.StatusServiceUnavailable, "号池无可用账号", "pool_exhausted")
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, h.baseFor(acct)+"/v1/models", nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), "internal")
		return
	}
	req.Header.Set("Authorization", "Bearer "+acct.APIKey)
	resp, err := h.Client.Do(req)
	if err != nil {
		writeError(w, http.StatusBadGateway, "上游不可达: "+err.Error(), "upstream_unavailable")
		return
	}
	defer resp.Body.Close()
	payload, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		copyHeaders(w.Header(), resp.Header)
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(payload)
		return
	}

	var doc map[string]any
	if err := json.Unmarshal(payload, &doc); err == nil {
		if h.Allowlist != nil {
			if data, ok := doc["data"].([]any); ok {
				filtered := make([]any, 0, len(data))
				for _, item := range data {
					if m, ok := item.(map[string]any); ok {
						if id, _ := m["id"].(string); h.Allowlist[id] {
							filtered = append(filtered, item)
						}
					}
				}
				doc["data"] = filtered
			}
		}
		doc["_pool"] = h.Pool.ModelMatrix()
		out, _ := json.Marshal(doc)
		payload = out
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(payload)
}

// ServeV1 代理 /v1/* 全部路径。
func (h *Handler) ServeV1(w http.ResponseWriter, r *http.Request) {
	if !h.Authorized(r) {
		writeError(w, http.StatusUnauthorized, "invalid local api key", "invalid_api_key")
		return
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "读取请求体失败", "bad_request")
		return
	}
	model := parseModel(body)
	if model != "" && h.Allowlist != nil && !h.Allowlist[model] {
		writeError(w, http.StatusForbidden, fmt.Sprintf("模型 %q 不在白名单内", model), "model_not_allowed")
		return
	}

	querySuffix := ""
	if r.URL.RawQuery != "" {
		querySuffix = "?" + r.URL.RawQuery
	}

	h.Requests++
	attempts := h.MaxRetry
	if n := len(h.Pool.All()); n > 0 && n < attempts {
		attempts = n
	}
	if attempts < 1 {
		attempts = 1
	}

	tried := map[string]bool{}
	for attempt := 0; attempt < attempts; attempt++ {
		acct := h.Pool.Pick(model, tried)
		if acct == nil {
			break
		}
		if !h.Pool.Acquire(acct) {
			tried[acct.ID] = true
			continue
		}

		// 基址按账号取：同一请求换号时，目标入口可能随账号切换。
		target := h.baseFor(acct) + r.URL.Path + querySuffix
		resp, release, err := h.roundTrip(r, target, body, acct)
		if err != nil {
			h.Pool.Release(acct)
			h.Pool.NoteError(acct, model, http.StatusBadGateway, err.Error())
			tried[acct.ID] = true
			h.UpstreamErrors++
			continue
		}

		if resp.StatusCode >= 400 {
			payload, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			release()
			h.Pool.Release(acct)
			act := h.Pool.NoteError(acct, model, resp.StatusCode, string(payload))
			tried[acct.ID] = true
			h.UpstreamErrors++
			if act.RetryOther && attempt < attempts-1 {
				h.Retries++
				continue
			}
			copyHeaders(w.Header(), resp.Header)
			if act.Cooldown != "" {
				w.Header().Set("x-sophteam-pool-action", act.Cooldown)
			}
			w.WriteHeader(resp.StatusCode)
			_, _ = w.Write(payload)
			return
		}

		ct := resp.Header.Get("Content-Type")
		if strings.Contains(ct, "text/event-stream") {
			// 流式：拿到响应头即返回，槽位在流结束后释放
			copyHeaders(w.Header(), resp.Header)
			w.WriteHeader(resp.StatusCode)
			flusher, _ := w.(http.Flusher)
			buf := make([]byte, 8192)
			for {
				n, rerr := resp.Body.Read(buf)
				if n > 0 {
					if _, werr := w.Write(buf[:n]); werr != nil {
						break
					}
					if flusher != nil {
						flusher.Flush()
					}
				}
				if rerr != nil {
					break
				}
			}
			_ = resp.Body.Close()
			release()
			h.Pool.Release(acct)
			h.Pool.NoteSuccess(acct, model, pool.Usage{})
			return
		}

		payload, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		release()
		h.Pool.Release(acct)
		h.Pool.NoteSuccess(acct, model, parseUsage(payload))
		copyHeaders(w.Header(), resp.Header)
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(payload)
		return
	}

	writeError(w, http.StatusServiceUnavailable, "号池暂无可用账号承接该模型", "pool_exhausted")
}

// roundTrip 发出上游请求。
//
// 返回的 release 必须由调用方在**读完 body 之后**调用，不能在这里 defer：
// 该函数只负责拿到响应头，body 是后面才读的。在此处 defer cancel 会在
// 返回瞬间切断 context，流式响应读到 TCP 缓冲耗尽就中断——非流式因为响应小、
// 一次性落在缓冲里，看起来是正常的。
func (h *Handler) roundTrip(r *http.Request, target string, body []byte, acct *pool.Account) (*http.Response, func(), error) {
	ctx := r.Context()
	release := func() {}
	if h.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, h.Timeout)
		release = cancel
	}
	var rd io.Reader
	if len(body) > 0 {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, r.Method, target, rd)
	if err != nil {
		release()
		return nil, func() {}, err
	}
	for k, vs := range r.Header {
		lower := strings.ToLower(k)
		if dropRequestHeaders[lower] {
			continue
		}
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	req.Header.Set("Authorization", "Bearer "+acct.APIKey)
	resp, err := h.Client.Do(req)
	if err != nil {
		release()
		return nil, func() {}, err
	}
	return resp, release, nil
}

func parseModel(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	var m struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &m); err != nil {
		return ""
	}
	return strings.TrimSpace(m.Model)
}

func parseUsage(payload []byte) pool.Usage {
	var doc struct {
		Usage struct {
			PromptTokens     int64 `json:"prompt_tokens"`
			CompletionTokens int64 `json:"completion_tokens"`
			TotalTokens      int64 `json:"total_tokens"`
			InputTokens      int64 `json:"input_tokens"`
			OutputTokens     int64 `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(payload, &doc); err != nil {
		return pool.Usage{}
	}
	u := doc.Usage
	pt, ct := u.PromptTokens, u.CompletionTokens
	if pt == 0 {
		pt = u.InputTokens
	}
	if ct == 0 {
		ct = u.OutputTokens
	}
	tt := u.TotalTokens
	if tt == 0 {
		tt = pt + ct
	}
	return pool.Usage{PromptTokens: pt, CompletionTokens: ct, TotalTokens: tt}
}

func copyHeaders(dst, src http.Header) {
	for k, vs := range src {
		if dropResponseHeaders[strings.ToLower(k)] {
			continue
		}
		for _, v := range vs {
			dst.Add(k, v)
		}
	}
}

func writeError(w http.ResponseWriter, status int, msg, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]string{"message": msg, "type": code, "code": code},
	})
}
