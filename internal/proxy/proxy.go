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
	"sort"
	"strings"
	"time"

	"github.com/rsfree/sophteam2api/internal/clientkeys"
	"github.com/rsfree/sophteam2api/internal/modelredirect"
	"github.com/rsfree/sophteam2api/internal/pool"
	"github.com/rsfree/sophteam2api/internal/reqlog"
	"github.com/rsfree/sophteam2api/internal/upstream"
)

// Handler 网关主处理器。
type Handler struct {
	Pool      *pool.Pool
	Upstream  string            // 例如 https://www.sophnet.com/api/open-apis
	LocalKey  string            // 环境里的全局调用密钥；为空表示不校验（除非配置了面板密钥）
	Keys      *clientkeys.Store // 面板新建的下游密钥；nil = 未启用
	Allowlist map[string]bool
	// Aliases 别名 → 上游真实模型名。别名让客户端可以用简短稳定的名字，
	// 也让「换套餐/换模型」不必改客户端代码。
	Aliases map[string]string
	// Redirects 面板维护的模型重定向（客户端名 → 上游 id）；nil = 未启用。
	// 与 Aliases 同名时 Redirects 优先（见 effectiveAliases）。
	Redirects *modelredirect.Store
	// SanitizeErrors 为真时把上游错误体收敛成四键信封；默认透传。
	SanitizeErrors bool
	// ReqLog 请求级明细；nil = 不记录。
	ReqLog *reqlog.Log
	// Cache 非流式响应缓存；nil 或 TTL=0 表示关闭。
	Cache    *responseCache
	MaxRetry int
	Timeout  time.Duration
	Client   *http.Client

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

// Authorized 校验下游密钥：环境里的全局 key（LOCAL_KEY）或面板新建的调用密钥。
//
// 兼容旧行为：LOCAL_KEY 为空且没有任何面板密钥时不做校验（仅建议回环场景）。
func (h *Handler) Authorized(r *http.Request) bool {
	auth := r.Header.Get("Authorization")
	token := ""
	if len(auth) > 7 && strings.EqualFold(auth[:7], "bearer ") {
		token = strings.TrimSpace(auth[7:])
	}
	if token == "" {
		token = strings.TrimSpace(r.Header.Get("x-api-key"))
	}
	if h.LocalKey == "" && (h.Keys == nil || h.Keys.Total() == 0) {
		return true
	}
	if h.LocalKey != "" && token == h.LocalKey {
		return true
	}
	return h.Keys != nil && h.Keys.Verify(token)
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

	effAliases := h.effectiveAliases()
	var doc map[string]any
	if err := json.Unmarshal(payload, &doc); err == nil {
		if data, ok := doc["data"].([]any); ok {
			filtered := make([]any, 0, len(data))
			for _, item := range data {
				m, ok := item.(map[string]any)
				if !ok {
					continue
				}
				id, _ := m["id"].(string)
				if h.Allowlist != nil && !h.Allowlist[id] {
					continue
				}
				// 该 id 已被别名/重定向接管：下方统一以虚拟模型条目输出，避免同一 id 出现两条。
				if _, shadowed := effAliases[id]; shadowed {
					continue
				}
				// 逐条标注实测状态。上游目录是平台全量（实测 78 个），而密钥套餐
				// 往往只覆盖其中一两个；不标注的话客户端只能拿 403 去逐个试错。
				m["_status"] = h.Pool.ModelStatus(id)
				filtered = append(filtered, m)
			}
			doc["data"] = filtered
		}
		// 别名与面板重定向以虚拟模型的形式追加，让客户端能像发现普通模型一样发现它们。
		if len(effAliases) > 0 {
			data, _ := doc["data"].([]any)
			for _, alias := range sortedKeys(effAliases) {
				target := effAliases[alias]
				data = append(data, map[string]any{
					"id":        alias,
					"object":    "model",
					"owned_by":  "sophteam",
					"_alias_of": target,
					"_status":   h.Pool.ModelStatus(target),
				})
			}
			doc["data"] = data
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
	start := time.Now()
	rec := reqlog.Entry{At: start, Channel: reqlog.ChannelV1, Path: r.URL.Path}
	// 用 defer 统一落账，避免换号/早退分支漏记。rec.Status == 0 表示
	// 请求在到达上游前就被本地拒绝（未授权 / 读体失败），不计入明细。
	defer func() {
		if h.ReqLog == nil || rec.Status == 0 {
			return
		}
		rec.LatencyMS = time.Since(start).Milliseconds()
		h.ReqLog.Add(rec)
	}()

	if !h.Authorized(r) {
		writeError(w, http.StatusUnauthorized, "invalid local api key", "invalid_api_key")
		return
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "读取请求体失败", "bad_request")
		return
	}
	// 别名/面板重定向先解析成上游真实模型名：选号、白名单校验、上游请求都要用真名。
	body, model := rewriteModel(body, h.effectiveAliases())
	if model != "" && h.Allowlist != nil && !h.Allowlist[model] {
		rec.Model, rec.Status = model, http.StatusForbidden
		rec.Error = "model_not_allowed"
		writeError(w, http.StatusForbidden, fmt.Sprintf("模型 %q 不在白名单内", model), "model_not_allowed")
		return
	}
	rec.Model = model

	// 只缓存确定性的非流式补全请求。流式无法缓存（客户端期待增量到达），
	// 其余路径（models、billing 等）本身就没有缓存价值。
	cacheable := h.Cache.Enabled() && r.Method == http.MethodPost &&
		strings.Contains(r.URL.Path, "/chat/completions")
	var ckey string
	if cacheable {
		var probe struct {
			Stream bool `json:"stream"`
		}
		_ = json.Unmarshal(body, &probe)
		if probe.Stream {
			cacheable = false
		} else {
			ckey = cacheKey(body)
			if hit, ok := h.Cache.get(ckey); ok {
				rec.Status, rec.CacheHit = http.StatusOK, true
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("x-sophteam-cache", "hit")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(hit)
				return
			}
		}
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
		rec.AccountID, rec.AccountLabel, rec.Attempts = acct.ID, acct.Label, attempt+1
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
			rec.Status = resp.StatusCode
			rec.Error = truncateErr(string(payload))
			copyHeaders(w.Header(), resp.Header)
			if act.Cooldown != "" {
				w.Header().Set("x-sophteam-pool-action", act.Cooldown)
			}
			// 默认原样透传上游错误体（客户端可能依赖上游业务码）；
			// 显式开启后统一收敛成四键信封，不回显上游文本。
			if h.SanitizeErrors {
				writeSanitizedError(w, resp.StatusCode)
				return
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
			rec.Status, rec.Stream = resp.StatusCode, true
			return
		}

		payload, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		release()
		h.Pool.Release(acct)
		u := parseUsage(payload)
		h.Pool.NoteSuccess(acct, model, u)
		rec.Status = resp.StatusCode
		rec.PromptTokens, rec.OutputTokens = int(u.PromptTokens), int(u.CompletionTokens)
		rec.CachedTokens = int(min(u.PromptTokens, u.CachedTokens))
		if cacheable && resp.StatusCode == http.StatusOK {
			h.Cache.put(ckey, payload)
			w.Header().Set("x-sophteam-cache", "miss")
		}
		copyHeaders(w.Header(), resp.Header)
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(payload)
		return
	}

	rec.Status, rec.Error = http.StatusServiceUnavailable, "pool_exhausted"
	writeError(w, http.StatusServiceUnavailable, "号池暂无可用账号承接该模型", "pool_exhausted")
}

// truncateErr 把上游错误体压到可读长度：明细是排障用的，不需要整页 HTML。
func truncateErr(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 240 {
		return s[:240] + "…"
	}
	return s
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
			// OpenAI 口径：prompt_tokens_details.cached_tokens；
			// Anthropic 口径：cache_read_input_tokens。两者取大值。
			PromptTokensDetails struct {
				CachedTokens int64 `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
			CacheReadInputTokens int64 `json:"cache_read_input_tokens"`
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
	cached := u.PromptTokensDetails.CachedTokens
	if u.CacheReadInputTokens > cached {
		cached = u.CacheReadInputTokens
	}
	if cached > pt {
		cached = pt
	}
	return pool.Usage{PromptTokens: pt, CompletionTokens: ct, TotalTokens: tt, CachedTokens: cached}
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

// writeSanitizedError 把上游错误收敛成固定文案的四键信封。
// 只保留状态码语义，不回显上游 message / request id / URL。
func writeSanitizedError(w http.ResponseWriter, status int) {
	typ, code, msg := "api_error", "upstream_error", "The upstream returned an error."
	switch {
	case status == 401:
		typ, code, msg = "authentication_error", "invalid_api_key", "The upstream rejected the credential."
	case status == 402:
		typ, code, msg = "billing_error", "insufficient_quota", "The upstream account has insufficient quota."
	case status == 403:
		typ, code, msg = "permission_error", "model_not_allowed", "The upstream denied access to this model."
	case status == 404:
		typ, code, msg = "not_found_error", "not_found", "The requested resource was not found."
	case status == 429:
		typ, code, msg = "rate_limit_error", "rate_limit_exceeded", "The upstream is rate limiting requests."
	case status >= 500:
		typ, code, msg = "api_error", "upstream_error", "The upstream returned an error."
	}
	w.Header().Del("Content-Length")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"message": msg, "type": typ, "code": code, "param": nil},
	})
}

// effectiveAliases 合并静态别名与面板重定向，重定向同名时覆盖别名。
// 每次请求取一次快照，面板保存后下一个请求即生效。
func (h *Handler) effectiveAliases() map[string]string {
	if h.Redirects == nil || h.Redirects.Len() == 0 {
		return h.Aliases
	}
	out := make(map[string]string, len(h.Aliases)+h.Redirects.Len())
	for k, v := range h.Aliases {
		out[k] = v
	}
	for _, r := range h.Redirects.List() {
		out[r.From] = r.To
	}
	return out
}

// ParseAliases 解析 "gmodel=GLM-5.3,fast=GLM-5.2" 形式的别名配置。
// 非法条目直接丢弃，不让一个写错的项把整份配置废掉。
func ParseAliases(raw string) map[string]string {
	out := map[string]string{}
	for _, kv := range strings.Split(raw, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(kv), "=")
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if !ok || k == "" || v == "" {
			continue
		}
		out[k] = v
	}
	return out
}

// rewriteModel 把请求体里的别名换成上游真实模型名。
// 只改 model 字段，其余原样保留；解析失败或不是别名时原样返回，绝不破坏请求。
func rewriteModel(body []byte, aliases map[string]string) ([]byte, string) {
	if len(aliases) == 0 || len(body) == 0 {
		return body, parseModel(body)
	}
	var doc map[string]json.RawMessage
	if json.Unmarshal(body, &doc) != nil {
		return body, parseModel(body)
	}
	raw, ok := doc["model"]
	if !ok {
		return body, ""
	}
	var name string
	if json.Unmarshal(raw, &name) != nil {
		return body, parseModel(body)
	}
	target, isAlias := aliases[name]
	if !isAlias {
		return body, name
	}
	b, err := json.Marshal(target)
	if err != nil {
		return body, name
	}
	doc["model"] = b
	out, err := json.Marshal(doc)
	if err != nil {
		return body, name
	}
	return out, target
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
