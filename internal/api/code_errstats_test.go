package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rsfree/sophteam2api/internal/code"
	"github.com/rsfree/sophteam2api/internal/codepool"
	"github.com/rsfree/sophteam2api/internal/errstats"
	"github.com/rsfree/sophteam2api/internal/onboard"
	"github.com/rsfree/sophteam2api/internal/reqlog"
	"github.com/rsfree/sophteam2api/internal/sat"
)

// 引擎错误终态（result is_error）：同时记录上游原始错误（尝试级）与客户端可见错误
// （最终态 HTTP 502，固定四键），并在客户端错误上附带产生它的上游原始形态。
func TestErrorStatsEngineErrorDualForm(t *testing.T) {
	s := offlineChat(t, `printf '%s\n' '{"type":"assistant","message":{"id":"a","content":[{"type":"text","text":"The model service rejected this request. Please check the request and try again."}]}}'
printf '%s\n' '{"type":"result","is_error":true,"error_code":500,"errors":["boom: upstream failed"],"usage":{"input_tokens":1,"output_tokens":2}}'
`)
	s.ErrStats = errstats.New()
	w := postChat(s, plainChat, s.AdminKey, "")
	checkChatError(t, w, http.StatusBadGateway, "invalid_upstream_response")

	snap := s.ErrStats.Snapshot(1)
	if snap.Total != 1 || len(snap.Entries) != 1 {
		t.Fatalf("上游尝试级 = %+v", snap.Entries)
	}
	e := snap.Entries[0]
	if e.Source != errstats.SourceUpstream || e.Kind != "engine_error" || e.BizCode != 500 ||
		e.Model != "GLM-5.3" || !strings.Contains(e.Message, "boom: upstream failed") {
		t.Fatalf("尝试级条目 = %+v", e)
	}
	if snap.ClientTotal != 1 || len(snap.ClientEntries) != 1 {
		t.Fatalf("客户端可见错误 = %+v", snap.ClientEntries)
	}
	ce := snap.ClientEntries[0]
	if ce.Status != http.StatusBadGateway || ce.Form != errstats.FormHTTP || ce.Code != "invalid_upstream_response" ||
		ce.Type != "api_error" || ce.Model != "GLM-5.3" || ce.Upstream == nil ||
		ce.Upstream.Kind != "engine_error" || ce.Upstream.BizCode != 500 || ce.Upstream.Source != errstats.SourceUpstream {
		t.Fatalf("客户端条目 = %+v upstream=%+v", ce, ce.Upstream)
	}
}

// 流式事件流缺失终态：尝试级记「流中断」，客户端可见错误是 SSE 流内 error 帧
// （HTTP 状态仍是 200，形态 sse_error_frame）。
func TestErrorStatsStreamInterruptedSSEFrame(t *testing.T) {
	s := offlineChat(t, `printf '%s\n' '{"type":"assistant","message":{"id":"a","content":[{"type":"text","text":"partial"}]}}'`+"\n")
	s.ErrStats = errstats.New()
	w := postChat(s, `{"stream":true,"messages":[{"role":"user","content":"hi"}]}`, s.AdminKey, "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"stream_interrupted"`) {
		t.Fatalf("流式响应 = %d %s", w.Code, w.Body.String())
	}
	snap := s.ErrStats.Snapshot(1)
	if len(snap.Entries) != 1 || snap.Entries[0].Kind != "stream_interrupted" || snap.Entries[0].Source != errstats.SourceStream {
		t.Fatalf("尝试级条目 = %+v", snap.Entries)
	}
	if len(snap.ClientEntries) != 1 {
		t.Fatalf("客户端条目 = %+v", snap.ClientEntries)
	}
	ce := snap.ClientEntries[0]
	if ce.Status != http.StatusOK || ce.Form != errstats.FormSSEErrorFrame || ce.Code != "stream_interrupted" ||
		ce.Upstream == nil || ce.Upstream.Kind != "stream_interrupted" {
		t.Fatalf("SSE 客户端条目 = %+v upstream=%+v", ce, ce.Upstream)
	}
	// 请求日志仍按 502 stream_interrupted 记（与既有口径一致）。
	rec := s.ReqLog.Recent(1, reqlog.Filter{})[0]
	if rec.Status != http.StatusBadGateway || rec.Error != "stream_interrupted" {
		t.Fatalf("请求日志 = %+v", rec)
	}
}

// 本地前置错误（模型未找到 404）：只有客户端可见错误，没有上游原始错误。
func TestErrorStatsLocalOnlyError(t *testing.T) {
	s := offlineChat(t, `printf '%s\n' '{"type":"result"}'`)
	s.ErrStats = errstats.New()
	checkChatError(t, postChat(s, `{"model":"no-such-model","messages":[{"role":"user","content":"hi"}]}`, s.AdminKey, ""), 404, "not_found")

	snap := s.ErrStats.Snapshot(1)
	if snap.Total != 0 || len(snap.Entries) != 0 {
		t.Fatalf("本地错误不应有上游尝试级记录: %+v", snap.Entries)
	}
	if len(snap.ClientEntries) != 1 {
		t.Fatalf("客户端条目 = %+v", snap.ClientEntries)
	}
	ce := snap.ClientEntries[0]
	if ce.Status != 404 || ce.Code != "not_found" || ce.Upstream != nil || ce.Model != "no-such-model" {
		t.Fatalf("本地客户端条目 = %+v", ce)
	}
}

// 错误分布 HTTP 接口：admin 鉴权、hours 参数、未接线返回空集。
func TestCodeErrorStatsEndpoint(t *testing.T) {
	s := offlineChat(t, `printf '%s\n' '{"type":"result"}'`)
	s.ErrStats = errstats.New()
	s.ErrStats.Record(errstats.Event{Kind: "timeout", Model: "GLM-5.3", Message: "engine timed out"})
	mux := http.NewServeMux()
	s.registerCode(mux, PanelAPI)
	req := httptest.NewRequest(http.MethodGet, PanelAPI+"/code/error_stats?hours=6", nil)
	req.Header.Set("Authorization", "Bearer "+s.AdminKey)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var snap errstats.Snapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}
	if snap.WindowHours != 6 || snap.Total != 1 || snap.Entries[0].Kind != "timeout" || len(snap.Entries[0].Hourly) != 6 {
		t.Fatalf("snapshot = %+v", snap)
	}

	// 未授权 → 401。
	bad := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodGet, PanelAPI+"/code/error_stats", nil)
	mux.ServeHTTP(bad, req2)
	if bad.Code != http.StatusUnauthorized {
		t.Fatalf("无密钥应 401，得到 %d", bad.Code)
	}

	// ErrStats=nil → 空集（hours 越界钳到 24）。
	s.ErrStats = nil
	w := httptest.NewRecorder()
	req3 := httptest.NewRequest(http.MethodGet, PanelAPI+"/code/error_stats?hours=999", nil)
	req3.Header.Set("Authorization", "Bearer "+s.AdminKey)
	mux.ServeHTTP(w, req3)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"entries":[]`) {
		t.Fatalf("nil 响应 = %d %s", w.Code, w.Body.String())
	}
	var empty errstats.Snapshot
	_ = json.Unmarshal(w.Body.Bytes(), &empty)
	if empty.WindowHours != errstats.MaxWindowHours {
		t.Fatalf("window_hours = %d", empty.WindowHours)
	}
}

// fakeSAT 是 Code 池选号测试用的假 Provider（主账号 + 备用账号各一个）。
type fakeSAT struct {
	tok    string
	logged bool
}

func (f *fakeSAT) LoggedIn() bool { return f.logged }
func (f *fakeSAT) SAT(context.Context) (string, error) {
	return f.tok, nil
}
func (f *fakeSAT) SATExpiring(context.Context) (string, int64, error) {
	return f.tok, 0, nil
}
func (f *fakeSAT) Status() map[string]any { return map[string]any{"logged_in": f.logged} }

// 请求日志记录 Code 池选中的账号（account_id / account_label）：两个新会话按游标
// 轮询落到 p1、p2，日志里可看到各自用了哪个号。
func TestReqLogRecordsCodeAccount(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "engine")
	script := `#!/bin/sh
set -eu
IFS= read -r init
id=$(printf '%s\n' "$init" | sed -n 's/.*"request_id":"\([^"]*\)".*/\1/p')
printf '{"type":"control_response","response":{"subtype":"success","request_id":"%s"}}\n' "$id"
IFS= read -r prompt
printf '%s\n' '{"type":"assistant","message":{"id":"a","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":3,"output_tokens":2}}}'
printf '%s\n' '{"type":"result","usage":{"input_tokens":3,"output_tokens":2}}'
`
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	pool := codepool.New(dir, sat.Config{}, &fakeSAT{tok: "sat-1", logged: true}, "p1")
	if _, err := pool.Add("p2", &fakeSAT{tok: "sat-2", logged: true}); err != nil {
		t.Fatal(err)
	}
	pool.SetSchedule(codepool.ScheduleRoundRobin, 2) // 本用例验证游标轮询落到 p1、p2（窗口 = 2 个号）
	s := &Server{
		AdminKey: randToken(16), LocalKey: randToken(16), CodeAllowLocalKey: true, ReqLog: reqlog.New(32),
		CodePool: pool,
		Code: code.New(code.Config{EnginePath: path, SAT: pool, DefaultModel: "GLM-5.3", DefaultWorkDir: dir,
			DisableTools: true, SystemPrompt: "test_prompt", ContextWindow: 400000, MaxOutputTokens: 321, Timeout: 10 * time.Second}),
	}
	catalogMu.Lock()
	catalogBySrv[s] = &catalogEntry{models: testCatalog(), at: time.Now()}
	catalogMu.Unlock()
	t.Cleanup(func() {
		catalogMu.Lock()
		delete(catalogBySrv, s)
		catalogMu.Unlock()
		closeChatSessions(s)
	})

	for _, msg := range []string{"one", "two"} {
		w := postChat(s, `{"messages":[{"role":"user","content":"`+msg+`"}]}`, s.AdminKey, "")
		if w.Code != http.StatusOK {
			t.Fatalf("请求 %s 失败: %d %s", msg, w.Code, w.Body.String())
		}
	}
	entries := s.ReqLog.Recent(2, reqlog.Filter{})
	if len(entries) != 2 {
		t.Fatalf("请求日志条数 = %d", len(entries))
	}
	// Recent 是时间倒序：entries[0] 是第二个请求（p2），entries[1] 是第一个（p1）。
	if entries[0].AccountLabel != "p2" || entries[0].AccountID == "" || entries[0].AccountID == "primary" {
		t.Fatalf("第二个请求账号 = %+v", entries[0])
	}
	if entries[1].AccountLabel != "p1" || entries[1].AccountID != "primary" {
		t.Fatalf("第一个请求账号 = %+v", entries[1])
	}
}

// stkp 套餐密钥导出接口：admin 鉴权 + 按 Web 会话查组织并 reveal 明文。
func TestStkpExportEndpoint(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/orgs/joined-org":
			_, _ = w.Write([]byte(`{"status":0,"result":[{"orgId":53751,"orgName":"个人团队","orgType":"individual"}]}`))
		case "/api/orgs/53751/token-plan/keys":
			_, _ = w.Write([]byte(`{"status":0,"result":[{"apiKeyId":367196,"apiKey":"stkp-mask***wyfQ","planCode":"REWARD"}]}`))
		case "/api/orgs/53751/token-plan/keys/reveal":
			_, _ = w.Write([]byte(`{"status":0,"result":{"apiKeyId":367196,"apiKey":"stkp-revealed0123456789abcdefghij","planCode":"REWARD"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(up.Close)
	s := &Server{AdminKey: "adm", Onboard: onboard.NewClient(up.URL, up.Client())}
	mux := http.NewServeMux()
	s.registerStkp(mux, PanelAPI)

	req := httptest.NewRequest(http.MethodPost, PanelAPI+"/stkp", strings.NewReader(`{"access_token":"web-session-token"}`))
	req.Header.Set("Authorization", "Bearer adm")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		OK  bool `json:"ok"`
		Org struct {
			ID string `json:"id"`
		} `json:"org"`
		Count    int `json:"count"`
		Revealed int `json:"revealed"`
		Keys     []struct {
			ID     string `json:"id"`
			APIKey string `json:"api_key"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if !out.OK || out.Org.ID != "53751" || out.Count != 1 || out.Revealed != 1 ||
		out.Keys[0].ID != "367196" || out.Keys[0].APIKey != "stkp-revealed0123456789abcdefghij" {
		t.Fatalf("stkp 导出结果 = %s", rec.Body.String())
	}

	// 非 admin → 401。
	req2 := httptest.NewRequest(http.MethodPost, PanelAPI+"/stkp", strings.NewReader(`{}`))
	req2.Header.Set("Authorization", "Bearer nope")
	rec2 := httptest.NewRecorder()
	mux.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusUnauthorized {
		t.Fatalf("非 admin 应 401，得到 %d", rec2.Code)
	}
}
