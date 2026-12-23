package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rsfree/sophteam2api/internal/code"
	"github.com/rsfree/sophteam2api/internal/mcp"
	"github.com/rsfree/sophteam2api/internal/reqlog"
)

type offlineProvider struct{}

func (offlineProvider) LoggedIn() bool                                     { return true }
func (offlineProvider) SAT(context.Context) (string, error)                { return "", nil }
func (offlineProvider) SATExpiring(context.Context) (string, int64, error) { return "", 0, nil }

// 只用本地管道模拟 initialize、用户消息和 MCP 控制回调。
func offlineChat(t *testing.T, body string) *Server {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "engine")
	script := `#!/bin/sh
set -eu
IFS= read -r init
case "$init" in *'"request_id":"cat-'*) exit 0 ;; esac
id=$(printf '%s\n' "$init" | sed -n 's/.*"request_id":"\([^"]*\)".*/\1/p')
printf '{"type":"control_response","response":{"subtype":"success","request_id":"%s"}}\n' "$id"
IFS= read -r prompt
case "$prompt" in
  *mcp_set_servers*) IFS= read -r prompt ;;
esac
` + body
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	s := &Server{
		AdminKey: randToken(16), LocalKey: randToken(16), CodeAllowLocalKey: true, ReqLog: reqlog.New(32),
		Code: code.New(code.Config{EnginePath: path, SAT: offlineProvider{}, DefaultModel: "GLM-5.3", DefaultWorkDir: dir,
			DisableTools: true, SystemPrompt: "test_prompt", ContextWindow: 400000, MaxOutputTokens: 321, Timeout: 10 * time.Second}),
	}
	catalogMu.Lock()
	catalogBySrv[s] = &catalogEntry{models: testCatalog(), at: time.Now()}
	catalogMu.Unlock()
	t.Cleanup(func() {
		catalogMu.Lock()
		delete(catalogBySrv, s)
		catalogMu.Unlock()
		toolsPool.mu.Lock()
		left := map[*toolSession]bool{}
		for id, ts := range toolsPool.byID {
			if ts.owner == sha256.Sum256([]byte(s.AdminKey)) {
				delete(toolsPool.byID, id)
				left[ts] = true
			}
		}
		toolsPool.mu.Unlock()
		for ts := range left {
			ts.sess.Close()
		}
		closeChatSessions(s)
	})
	return s
}

func postChat(s *Server, body, token, dir string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/code/v1/chat/completions", strings.NewReader(body))
	r.Header.Set("x-api-key", token)
	if dir != "" {
		r.Header.Set("X-Sophteam-Workdir", dir)
	}
	w := httptest.NewRecorder()
	s.chatCompletions(w, r)
	return w
}

func checkChatError(t *testing.T, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	var body map[string]map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || len(body["error"]) != 4 || body["error"]["code"] != code || w.Code != status {
		t.Fatalf("预期 %d %s，得到 %d %s", status, code, w.Code, w.Body.String())
	}
}

const plainChat = `{"messages":[{"role":"user","content":"chat"}]}`

func TestChatPriceAndDefaultModel(t *testing.T) {
	s := offlineChat(t, `printf '%s\n' '{"type":"result"}'`)
	s.Chat.MaxPrice = .5
	checkChatError(t, postChat(s, plainChat, s.AdminKey, ""), 403, "model_price_exceeded")
	if got := s.ReqLog.Recent(1, reqlog.Filter{})[0].Model; got != "GLM-5.3" {
		t.Fatalf("日志模型 %q", got)
	}
	s.Chat.MaxPrice = 1
	w := postChat(s, plainChat, s.AdminKey, "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"model":"GLM-5.3"`) {
		t.Fatalf("配置模型回显 %s", w.Body.String())
	}

	catalogMu.Lock()
	delete(catalogBySrv, s)
	catalogMu.Unlock()
	checkChatError(t, postChat(s, plainChat, s.AdminKey, ""), 503, "service_unavailable")
	s.Chat.MaxPrice = 0
	if w := postChat(s, plainChat, s.AdminKey, ""); w.Code != 200 {
		t.Fatalf("不限价时目录失败仍应允许生成 %d %s", w.Code, w.Body.String())
	}
	s.Code = code.New(code.Config{})
	postChat(s, plainChat, s.AdminKey, "")
	if got := s.ReqLog.Recent(1, reqlog.Filter{})[0].Model; got != "auto" {
		t.Fatalf("未使用 auto，得到 %q", got)
	}
}

func TestChatWorkdirPolicyAtEntry(t *testing.T) {
	s := offlineChat(t, `printf '%s\n' '{"type":"result"}'`)
	root := t.TempDir()
	regular := filepath.Join(root, "file")
	if err := os.WriteFile(regular, nil, 0600); err != nil {
		t.Fatal(err)
	}
	checkChatError(t, postChat(s, plainChat, s.AdminKey, root), 400, "workdir_denied")
	s.Chat.WorkRoot = root
	for _, raw := range []string{regular, " ", t.TempDir()} {
		checkChatError(t, postChat(s, plainChat, s.AdminKey, raw), 400, "workdir_denied")
	}
	if w := postChat(s, plainChat, s.AdminKey, root); w.Code != 200 {
		t.Fatalf("显式目录 %d %s", w.Code, w.Body.String())
	}
	// 未带目录头不校验默认目录：默认目录由管理员配置，客户端不可控（生产为 /app 而 WorkRoot=/tmp）。
	if w := postChat(s, plainChat, s.AdminKey, ""); w.Code != 200 {
		t.Fatalf("未带头应沿用默认目录，实际 %d %s", w.Code, w.Body.String())
	}
}

// 禁用内置工具时系统提示末尾会追加工具边界声明：无客户端工具时说「没有任何可用工具」，
// 有客户端 MCP 工具时改成「只可使用客户端工具」（不能否定 MCP 工具，否则模型会放弃 tool_calls）。
const engineSystemPrompt = "test_prompt\n\n" + code.NoToolsSystemPrompt
const engineClientToolsPrompt = "test_prompt\n\n" + code.ClientToolsSystemPrompt

const checkEngineArgs = `
[ "$QODER_EXPOSE_TOKEN_USAGE" = 1 ]
case " $* " in
 *" --model gmodel "*" --tools  --thinking disabled --context-window 400000 --settings "*'"maxTokens":321'*) ;;
 *) exit 7 ;;
esac
case " $* " in
 *"--allowed-tools"*)
   case " $* " in *" --system-prompt ` + engineClientToolsPrompt + ` --tools "* ) ;; *) exit 14 ;; esac ;;
 *)
   case " $* " in *" --system-prompt ` + engineSystemPrompt + ` --tools "* ) ;; *) exit 15 ;; esac ;;
esac
`

const toolStart = `{"tools":[{"type":"function","function":{"name":"echo"}}],"thinking":{"type":"disabled","budget":30},"temperature":1,"top_p":0.3,"max_tokens":2,"stop":"END","messages":[{"role":"user","content":[{"type":"text","text":"hi"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]}]}`

const parallelEngine = checkEngineArgs + `
case "$*" in *"--allowed-tools mcp__client_tools__echo"*) ;; *) exit 8 ;; esac
case "$prompt" in *'"data":"AAAA"'*) ;; *) exit 9 ;; esac
printf '%s\n' '{"type":"assistant","message":{"id":"a","content":[{"type":"text","text":"abcdefghijklmnop"}],"usage":{"input_tokens":100,"output_tokens":90,"credits":1}}}'
printf '%s\n' '{"type":"control_request","request_id":"one","request":{"type":"mcp_message","message":{"id":1,"method":"tools/call","params":{"name":"echo","arguments":{"a":1}}}}}'
printf '%s\n' '{"type":"control_request","request_id":"two","request":{"type":"mcp_message","message":{"id":"1","method":"tools/call","params":{"name":"echo","arguments":{"a":2}}}}}'
IFS= read -r first
IFS= read -r second
for line in "$first" "$second"; do
  case "$line" in
    *'"request_id":"one"'*'"id":1,'*'"text":"first"'*|*'"request_id":"two"'*'"id":"1"'*'"text":"second"'*) ;;
    *) exit 10 ;;
  esac
done
printf '%s\n' '{"type":"assistant","message":{"id":"b","content":[{"type":"text","text":"final result"}]}}'
printf '%s\n' '{"type":"result","usage":{"input_tokens":150,"output_tokens":110},"total_credits":1.5}'
`

func beginParallel(t *testing.T, s *Server, dir string) []toolCall {
	t.Helper()
	w := postChat(s, toolStart, s.AdminKey, dir)
	var body struct {
		Model   string
		Choices []struct {
			Message chatMessage
			Finish  string `json:"finish_reason"`
		}
		Usage map[string]int
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != 200 || body.Model != "GLM-5.3" || len(body.Choices) != 1 || body.Choices[0].Finish != "tool_calls" || len(body.Choices[0].Message.ToolCalls) != 2 || body.Usage["completion_tokens"] >= 90 {
		t.Fatalf("工具首轮 %d %s", w.Code, w.Body.String())
	}
	e := s.ReqLog.Recent(1, reqlog.Filter{})[0]
	if e.OutputTokens != 90 || e.Credits != 1 || e.PromptTokens != 100 {
		t.Fatalf("工具首轮日志 %+v", e)
	}
	return body.Choices[0].Message.ToolCalls
}

func backfillBody(options string, ids ...string) string {
	var msgs []string
	for i, id := range ids {
		msgs = append(msgs, fmt.Sprintf(`{"role":"tool","tool_call_id":%q,"content":%q}`, id, []string{"first", "second"}[i%2]))
	}
	return "{" + options + `"messages":[` + strings.Join(msgs, ",") + "]}"
}

func TestToolBatchIsolationAndPolicy(t *testing.T) {
	s := offlineChat(t, parallelEngine)
	root := t.TempDir()
	child := filepath.Join(root, "sub")
	if err := os.Mkdir(child, 0700); err != nil {
		t.Fatal(err)
	}
	s.Chat.WorkRoot = root
	var logs bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(prev)
	a := beginParallel(t, s, child)
	b := beginParallel(t, s, root)
	if !strings.Contains(logs.String(), "ignored_params=temperature,top_p\n") || strings.Contains(logs.String(), "max_tokens") || strings.Contains(logs.String(), "stop") {
		t.Fatalf("采样日志 %s", logs.String())
	}
	first, second := a[0].ID, a[1].ID
	live := toolsPool.peek(first)
	if live == nil || live == toolsPool.peek(b[0].ID) || live.alias != "gmodel" || live.display != "GLM-5.3" {
		t.Fatal("会话未隔离或绑定模型")
	}
	for _, test := range []struct{ body, token, dir, code string }{
		{backfillBody("", first, b[0].ID), s.AdminKey, "", "invalid_request"},
		{backfillBody("", first, "orphan"), s.AdminKey, "", "invalid_request"},
		{backfillBody("", "orphan", first), s.AdminKey, "", "invalid_request"},
		{backfillBody("", first), s.LocalKey, "", "invalid_request"},
		{backfillBody(`"model":"auto",`, first), s.AdminKey, "", "invalid_request"},
		{backfillBody("", first), s.AdminKey, root, "workdir_denied"},
		{backfillBody("", first), s.AdminKey, t.TempDir(), "workdir_denied"},
	} {
		checkChatError(t, postChat(s, test.body, test.token, test.dir), 400, test.code)
	}
	s.Chat.MaxPrice = .5
	checkChatError(t, postChat(s, backfillBody("", first, second), s.AdminKey, ""), 403, "model_price_exceeded")
	if toolsPool.peek(first) != live || toolsPool.peek(second) != live || live.sess.PendingTools() != 2 || toolsPool.peek(b[0].ID).sess.PendingTools() != 2 {
		t.Fatal("拒绝回填时消费了会话")
	}
	s.Chat.MaxPrice = 1
	opts := `"model":"GMODEL","tools":[{"type":"other"}],"tool_choice":"none","thinking":"other","reasoning_effort":"other","max_tokens":2,`
	w := postChat(s, backfillBody(opts, first, second, first), s.AdminKey, child)
	for _, want := range []string{`"model":"GLM-5.3"`, `"content":"fina"`, `"finish_reason":"length"`, `"completion_tokens":1`, `"prompt_tokens":50`} {
		if w.Code != 200 || !strings.Contains(w.Body.String(), want) {
			t.Fatalf("回填响应缺少 %s，%d %s", want, w.Code, w.Body.String())
		}
	}
	e := s.ReqLog.Recent(1, reqlog.Filter{})[0]
	if e.OutputTokens != 20 || e.PromptTokens != 50 || e.Credits != .5 || e.Model != "GLM-5.3" {
		t.Fatalf("回填日志 %+v", e)
	}
	checkChatError(t, postChat(s, backfillBody("", first), s.AdminKey, child), 400, "invalid_request")
}

func TestToolConcurrentBackfill(t *testing.T) {
	s := offlineChat(t, parallelEngine)
	calls := beginParallel(t, s, "")
	results := make(chan *httptest.ResponseRecorder, 2)
	for i, c := range calls {
		body := backfillBody("", c.ID)
		if i == 1 {
			body = strings.Replace(body, "first", "second", 1)
		}
		go func() { results <- postChat(s, body, s.AdminKey, "") }()
	}
	var partial, final int
	for range 2 {
		w := <-results
		body := w.Body.String()
		if w.Code != 200 || !strings.Contains(body, `"model":"GLM-5.3"`) {
			t.Fatalf("并发回填 %d %s", w.Code, body)
		}
		if strings.Contains(body, `"finish_reason":"tool_calls"`) && strings.Contains(body, `"total_tokens":0`) {
			partial++
		}
		if strings.Contains(body, `"content":"final result"`) && strings.Contains(body, `"total_tokens":70`) {
			final++
		}
	}
	if partial != 1 || final != 1 {
		t.Fatalf("部分 %d 最终 %d", partial, final)
	}
}

func TestToolPoolGC(t *testing.T) {
	s := offlineChat(t, parallelEngine)
	calls := beginParallel(t, s, "")
	ts := toolsPool.peek(calls[0].ID)
	toolsPool.release(ts)
	defer ts.sess.Close()
	p := toolPool{byID: make(map[string]*toolSession)}
	fresh := &toolSession{}
	p.put(fresh, []mcp.Call{{ID: json.RawMessage("1")}})
	p.put(ts, []mcp.Call{{ID: json.RawMessage("1")}, {ID: json.RawMessage(`"1"`)}})
	ts.at = time.Now().Add(-toolSessionTTL)
	if n := p.gc(); n != 1 || len(p.byID) != 1 || p.peek(fresh.calls[0].ID) != fresh || p.gc() != 0 {
		t.Fatalf("回收 %d 次，剩余 %d", n, len(p.byID))
	}
	done := make(chan struct{})
	go func() { ts.sess.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("过期会话没有 Close")
	}
}

func TestChatLogsRawEstimatedAndFailedStreams(t *testing.T) {
	for _, tc := range []struct {
		name, usage string
		in, out     int
	}{
		{"raw", `"input_tokens":11,"output_tokens":900`, 11, 900},
		{"estimated", `"context_usage_ratio":0.001`, 400, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := offlineChat(t, checkEngineArgs+`
printf '%s\n' '{"type":"assistant","message":{"content":[{"type":"text","text":"abcdEND123456789"}]}}'
printf '%s\n' '{"type":"result","usage":{`+tc.usage+`},"total_credits":1.5}'
`)
			for _, stream := range []bool{true, false} {
				for _, tools := range []string{"", `"tools":[{"name":"echo"}],`} {
					body := fmt.Sprintf(`{%s"thinking":"disabled","stream":%t,"stop":"END","messages":[{"role":"user","content":"hi"}]}`, tools, stream)
					w := postChat(s, body, s.AdminKey, "")
					data := w.Body.String()
					if w.Code != 200 || !strings.Contains(data, `"completion_tokens":1,`) || !strings.Contains(data, `"finish_reason":"length"`) || strings.Contains(data, "END") {
						t.Fatalf("stream=%t tools=%t %d %s", stream, tools != "", w.Code, data)
					}
					if stream && !(strings.Index(data, `"finish_reason":"length"`) < strings.Index(data, `"usage":`) && strings.HasSuffix(data, "data: [DONE]\n\n")) {
						t.Fatalf("流式帧顺序 %s", data)
					}
					e := s.ReqLog.Recent(1, reqlog.Filter{})[0]
					if e.Status != 200 || e.Error != "" || e.Stream != stream || e.OutputTokens != tc.out || e.PromptTokens != tc.in || e.Credits != 1.5 {
						t.Fatalf("日志 %+v", e)
					}
				}
			}
		})
	}
	s := offlineChat(t, `printf '%s\n' '{"type":"result","is_error":true,"message":"private","usage":{"output_tokens":12},"total_credits":1}'`)
	w := postChat(s, `{"stream":true,"messages":[{"role":"user","content":"hi"}]}`, s.AdminKey, "")
	errs := s.ReqLog.Recent(1, reqlog.Filter{OnlyError: true})
	if w.Code != 200 || strings.Contains(w.Body.String(), "private") || !strings.Contains(w.Body.String(), "stream_interrupted") ||
		len(errs) != 1 || errs[0].Error == "" || errs[0].Status != 502 || errs[0].OutputTokens != 12 || errs[0].Credits != 1 || s.ReqLog.Stats().Failed != 1 {
		t.Fatalf("流式错误日志 %v，响应 %s", errs, w.Body.String())
	}
}

func TestToolHistoryPairingAndMixedOrphans(t *testing.T) {
	closed := toolCall{ID: "old"}
	closed.Function.Name = "finished"
	open := toolCall{ID: "next"}
	open.Function.Name = "waiting"
	msgs := []chatMessage{
		{Role: "assistant", ToolCalls: []toolCall{closed, open}},
		{Role: "tool", ToolCallID: "old", Content: json.RawMessage(`"done"`)},
		{Role: "user", Content: json.RawMessage(`"go"`)},
	}
	prompt, backfill, err := prepareToolTurn(&chatRequest{Messages: msgs})
	if err != nil || len(backfill) != 0 || strings.Count(prompt, "结果未回传") != 1 || !strings.Contains(prompt, "waiting()，结果未回传") || !strings.Contains(prompt, "done") {
		t.Fatalf("历史配对失败 %s %v", prompt, err)
	}
	ts := &toolSession{}
	toolsPool.put(ts, []mcp.Call{{ID: json.RawMessage("1")}})
	defer toolsPool.release(ts)
	result := chatMessage{Role: "tool", ToolCallID: ts.calls[0].ID, Content: json.RawMessage(`"first"`)}
	dup := result
	dup.Content = json.RawMessage(`"second"`)
	req := &chatRequest{Messages: append(msgs, result, dup)}
	_, backfill, err = prepareToolTurn(req)
	if err != nil || len(backfill) != 1 || contentText(backfill[0].Content) != "first" {
		t.Fatalf("回填 %v %v", backfill, err)
	}
	req.Messages[1].ToolCallID = "orphan"
	if _, _, err := prepareToolTurn(req); err == nil {
		t.Fatal("不能忽略前序孤儿结果")
	}
}

func TestToolUsageSnapshotsAndParallelDelivery(t *testing.T) {
	sess, events, calls, _ := newDriveSession()
	ts := &toolSession{sess: sess, alias: "gmodel", display: "GLM-5.3"}
	defer toolsPool.release(ts)
	s := &Server{Code: code.New(code.Config{})}
	events <- []byte(`{"type":"assistant","message":{"id":"a","usage":{"input_tokens":5,"output_tokens":9}}}`)
	events <- []byte(`{"type":"assistant","message":{"id":"a","usage":{"input_tokens":20,"output_tokens":15}}}`)
	events <- []byte(`{"type":"assistant","message":{"id":"b","content":[{"type":"tool_use","name":"mcp__x__a","id":"t1"},{"type":"tool_use","name":"mcp__x__b","id":"t2"}],"usage":{"input_tokens":30,"output_tokens":10,"credits":1}}}`)
	calls <- mcp.Call{ID: json.RawMessage("1"), Name: "one"}
	drive := func() (reqlog.Entry, string) {
		t.Helper()
		ts.mu.Lock()
		defer ts.mu.Unlock()
		var rec reqlog.Entry
		w := httptest.NewRecorder()
		s.driveToolSession(w, httptest.NewRequest("POST", "/", nil), chatRequest{}, ts, &rec)
		toolsPool.release(ts)
		return rec, w.Body.String()
	}
	e, _ := drive()
	if e.PromptTokens != 30 || e.OutputTokens != 10 || e.Credits != 1 || ts.pending != 1 {
		t.Fatalf("最后用量 %+v pending=%d", e, ts.pending)
	}
	events <- []byte(`{"type":"assistant","message":{"id":"b","usage":{"input_tokens":30,"output_tokens":10,"credits":1}}}`)
	calls <- mcp.Call{ID: json.RawMessage("2"), Name: "very_long_name", Arguments: json.RawMessage(`{"abc":"abcdef"}`)}
	e, data := drive()
	if e.OutputTokens != 0 || e.PromptTokens != 0 || e.Credits != 0 || ts.pending != 0 || !strings.Contains(data, `"total_tokens":0`) {
		t.Fatalf("并行续交付 %+v %s", e, data)
	}
	events <- []byte(`{"type":"assistant","message":{"id":"c","usage":{"context_usage_ratio":0.001,"credits":0.5}}}`)
	events <- []byte(`{"type":"assistant","message":{"id":"a","usage":{"input_tokens":888,"credits":123}}}`)
	calls <- mcp.Call{ID: json.RawMessage("3"), Name: "echo", Arguments: json.RawMessage(`{"x":"abcde"}`)}
	e, data = drive()
	if e.PromptTokens != 180 || e.OutputTokens != estimateCompletion(`echo{"x":"abcde"}`) || e.Credits != .5 || !strings.Contains(data, `"prompt_tokens":180`) || ts.prior.Credits != 1.5 {
		t.Fatalf("仅有 ratio/credits 的快照 %+v %s", e, data)
	}
}

func TestToolUsageTimeoutSubtractsEstimate(t *testing.T) {
	s := offlineChat(t, `
printf '%s\n' '{"type":"assistant","message":{"id":"first","content":[{"type":"text","text":"abcd"}]}}'
printf '%s\n' '{"type":"control_request","request_id":"one","request":{"type":"mcp_message","message":{"id":1,"method":"tools/call","params":{"name":"echo","arguments":{"x":"abcde"}}}}}'
IFS= read -r reply
printf '%s\n' '{"type":"assistant","message":{"id":"first","usage":{"input_tokens":40,"output_tokens":30}}}'
printf '%s\n' '{"type":"assistant","message":{"id":"last","content":[{"type":"text","text":"final"}]}}'
printf '%s\n' '{"type":"result","usage":{"input_tokens":55,"output_tokens":50}}'
`)
	w := postChat(s, toolStart, s.AdminKey, "")
	var out struct {
		Choices []struct{ Message chatMessage }
		Usage   map[string]int
	}
	est := estimateCompletion(`abcdecho{"x":"abcde"}`)
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || len(out.Choices) != 1 || len(out.Choices[0].Message.ToolCalls) != 1 || out.Usage["completion_tokens"] != est {
		t.Fatalf("估算 %s", w.Body.String())
	}
	id := out.Choices[0].Message.ToolCalls[0].ID
	w = postChat(s, backfillBody("", id), s.AdminKey, "")
	if !strings.Contains(w.Body.String(), fmt.Sprintf(`"completion_tokens":%d`, 50-est)) || !strings.Contains(w.Body.String(), `"prompt_tokens":55`) || s.ReqLog.Stats().Tokens != 105 {
		t.Fatalf("差分 %s %+v", w.Body.String(), s.ReqLog.Stats())
	}
}

func TestToolDuplicateConcurrentBackfill(t *testing.T) {
	s := offlineChat(t, parallelEngine)
	calls := beginParallel(t, s, "")
	body := backfillBody("", calls[0].ID)
	start := make(chan struct{})
	results := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() {
			<-start
			results <- postChat(s, body, s.AdminKey, "")
		}()
	}
	close(start)
	accepted := 0
	for range 2 {
		w := <-results
		if w.Code == 200 {
			accepted++
			if !strings.Contains(w.Body.String(), calls[1].ID) || strings.Contains(w.Body.String(), calls[0].ID) {
				t.Fatalf("应只返回剩余调用 %s", w.Body.String())
			}
		} else {
			checkChatError(t, w, http.StatusBadRequest, "invalid_request")
		}
	}
	if accepted != 1 {
		t.Fatalf("同一个 ID 被接受 %d 次", accepted)
	}
	last := strings.Replace(backfillBody("", calls[1].ID), "first", "second", 1)
	w := postChat(s, last, s.AdminKey, "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"content":"final result"`) {
		t.Fatalf("重放破坏剩余会话 %s", w.Body.String())
	}
}
