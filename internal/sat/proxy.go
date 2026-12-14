package sat

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/rsfree/sophteam2api/internal/clientkeys"
	"github.com/rsfree/sophteam2api/internal/reqlog"
)

// Proxy 把下游请求转发到推理中继，凭证由 SAT 服务按需签发。
//
// 与号池链路并存但互不干扰：/v1/* 走 stkp 密钥池，/sat/v1/* 走设备授权 + 租约。
type Proxy struct {
	Service   *Service
	LocalKey  string
	Allowlist map[string]bool
	Timeout   time.Duration
	Client    *http.Client

	// Logf 便于观察 401 重试与上游错误。
	Logf func(string, ...any)
	// ReqLog 请求级明细；nil = 不记录。
	ReqLog *reqlog.Log
	// Keys 面板新建的下游密钥；nil = 未启用（只认 LOCAL_KEY）。
	Keys *clientkeys.Store
}

// NewProxy 构造转发器。
func NewProxy(svc *Service, localKey string, allowlist map[string]bool, timeout time.Duration) *Proxy {
	if timeout <= 0 {
		timeout = 600 * time.Second
	}
	return &Proxy{
		Service:   svc,
		LocalKey:  localKey,
		Allowlist: allowlist,
		Timeout:   timeout,
		Client: &http.Client{
			Timeout: timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		Logf: func(string, ...any) {},
	}
}

var dropHeaders = map[string]bool{
	"host": true, "content-length": true, "authorization": true, "x-api-key": true,
	"connection": true, "accept-encoding": true, "transfer-encoding": true,
	"upgrade": true, "proxy-authorization": true,
}

var dropResponseHeaders = map[string]bool{
	"content-encoding": true, "content-length": true, "transfer-encoding": true,
	"connection": true, "keep-alive": true, "proxy-authenticate": true,
	"trailer": true, "upgrade": true,
}

// Authorized 校验下游密钥，规则与主网关一致（LOCAL_KEY 或面板新建的调用密钥）。
func (p *Proxy) Authorized(r *http.Request) bool {
	auth := r.Header.Get("Authorization")
	token := ""
	if len(auth) > 7 && strings.EqualFold(auth[:7], "bearer ") {
		token = strings.TrimSpace(auth[7:])
	}
	if token == "" {
		token = strings.TrimSpace(r.Header.Get("x-api-key"))
	}
	if p.LocalKey == "" && (p.Keys == nil || p.Keys.Total() == 0) {
		return true
	}
	if p.LocalKey != "" && token == p.LocalKey {
		return true
	}
	return p.Keys != nil && p.Keys.Verify(token)
}

// ServeModels 代理模型目录。
func (p *Proxy) ServeModels(w http.ResponseWriter, r *http.Request) {
	if !p.Authorized(r) {
		writeErr(w, http.StatusUnauthorized, "invalid local api key", "invalid_api_key")
		return
	}
	if !p.Service.LoggedIn() {
		writeErr(w, http.StatusServiceUnavailable, "SAT 未登录：先完成设备授权", "sat_not_logged_in")
		return
	}
	body, status, err := p.do(r, "/v1/models", nil)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "上游不可达: "+err.Error(), "upstream_unavailable")
		return
	}
	var doc map[string]any
	if json.Unmarshal(body, &doc) == nil {
		if p.Allowlist != nil {
			if data, ok := doc["data"].([]any); ok {
				filtered := make([]any, 0, len(data))
				for _, item := range data {
					if m, ok := item.(map[string]any); ok {
						if id, _ := m["id"].(string); p.Allowlist[id] {
							filtered = append(filtered, item)
						}
					}
				}
				doc["data"] = filtered
			}
		}
		doc["_sat"] = true
		body, _ = json.Marshal(doc)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// ServeV1 代理 /sat/v1/*。传入的 path 已带 /sat 前缀，转发时剥掉。
func (p *Proxy) ServeV1(w http.ResponseWriter, r *http.Request) {
	if !p.Authorized(r) {
		writeErr(w, http.StatusUnauthorized, "invalid local api key", "invalid_api_key")
		return
	}
	start := time.Now()
	rec := reqlog.Entry{At: start, Channel: reqlog.ChannelSAT, Path: r.URL.Path}
	defer func() {
		if p.ReqLog == nil || rec.Status == 0 {
			return
		}
		rec.LatencyMS = time.Since(start).Milliseconds()
		p.ReqLog.Add(rec)
	}()
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		rec.Status = http.StatusBadRequest
		writeErr(w, http.StatusBadRequest, "读取请求体失败", "bad_request")
		return
	}
	rec.Model = parseModel(raw)
	if !p.Service.LoggedIn() {
		rec.Status = http.StatusServiceUnavailable
		rec.Error = "sat_not_logged_in"
		writeErr(w, http.StatusServiceUnavailable, "SAT 未登录：先完成设备授权", "sat_not_logged_in")
		return
	}
	if model := rec.Model; model != "" && p.Allowlist != nil && !p.Allowlist[model] {
		rec.Status = http.StatusForbidden
		rec.Error = "model_not_allowed"
		writeErr(w, http.StatusForbidden, fmt.Sprintf("模型 %q 不在白名单内", model), "model_not_allowed")
		return
	}

	path := strings.TrimPrefix(r.URL.Path, "/sat")
	if r.URL.RawQuery != "" {
		path += "?" + r.URL.RawQuery
	}
	resp, err := p.forward(r, path, raw)
	if err != nil {
		rec.Status = http.StatusBadGateway
		rec.Error = "upstream_unavailable"
		writeErr(w, http.StatusBadGateway, "上游不可达: "+err.Error(), "upstream_unavailable")
		return
	}
	// SAT 过期或租约轮换时上游会回 401：作废缓存，重签一次。
	if resp.StatusCode == http.StatusUnauthorized {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		p.Logf("[sat] 上游 401，重签 SAT 后重试 %s", path)
		p.Service.InvalidateSAT()
		resp, err = p.forward(r, path, raw)
		if err != nil {
			rec.Status = http.StatusBadGateway
			rec.Error = "upstream_unavailable"
			writeErr(w, http.StatusBadGateway, "重签后仍不可达: "+err.Error(), "upstream_unavailable")
			return
		}
	}
	defer resp.Body.Close()
	rec.Status = resp.StatusCode
	rec.Stream = strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream")
	if rec.Status >= 400 {
		rec.Error = fmt.Sprintf("upstream %d", rec.Status)
	}

	copyHeader(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	if strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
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
		return
	}
	_, _ = io.Copy(w, resp.Body)
}

// do 用于非流式短请求（模型目录）。
func (p *Proxy) do(r *http.Request, path string, body []byte) ([]byte, int, error) {
	resp, err := p.forward(r, path, body)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return out, resp.StatusCode, nil
}

func (p *Proxy) forward(r *http.Request, path string, body []byte) (*http.Response, error) {
	ctx := r.Context()
	token, err := p.Service.SAT(ctx)
	if err != nil {
		return nil, err
	}
	var rd io.Reader
	if len(body) > 0 {
		rd = bytes.NewReader(body)
	}
	target := p.Service.RelayBase() + path
	req, err := http.NewRequestWithContext(ctx, r.Method, target, rd)
	if err != nil {
		return nil, err
	}
	for k, vs := range r.Header {
		if dropHeaders[strings.ToLower(k)] {
			continue
		}
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	return p.Client.Do(req)
}

func copyHeader(dst, src http.Header) {
	for k, vs := range src {
		if dropResponseHeaders[strings.ToLower(k)] {
			continue
		}
		for _, v := range vs {
			dst.Add(k, v)
		}
	}
}

func parseModel(body []byte) string {
	var m struct {
		Model string `json:"model"`
	}
	if json.Unmarshal(body, &m) != nil {
		return ""
	}
	return m.Model
}

func writeErr(w http.ResponseWriter, status int, msg, code string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]string{"message": msg, "code": code, "type": "sophteam_sat"},
	})
}

// NotGateway 明确回绝 SAT 直连推理网关。
//
// 实测：SAT 在 SophNet /v1 上一律 401「授权信息不正确」，但在
// api3.qoder.sh 上鉴权通过（返回的是业务错误而非 401），说明它是
// Qoder Agent 的凭证，不是 OpenAI 兼容网关的 Bearer。
// 保留一个显式回绝，避免把「能签发 SAT」误当成「能调 /v1」。
func NotGateway() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		writeErr(w, http.StatusNotImplemented,
			"SAT 仅适用于 Qoder Agent 协议，不能作为 SophNet /v1 的 Bearer；如已确认后端支持中继凭证，可设 SOPHTEAM_SAT_RELAY_PROXY=true 启用实验转发",
			"sat_not_gateway_credential")
	}
}
