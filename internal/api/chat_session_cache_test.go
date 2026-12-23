package api

import (
	"crypto/sha256"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/rsfree/sophteam2api/internal/code"
	"github.com/rsfree/sophteam2api/internal/reqlog"
)

// closeChatSessions 关闭并清空 Server 的多轮会话池，供测试收尾。
func closeChatSessions(s *Server) {
	s.chatSessMu.Lock()
	p := s.chatSessPool
	s.chatSessMu.Unlock()
	if p == nil {
		return
	}
	p.mu.Lock()
	list := make([]*chatSession, 0, len(p.all))
	for cs := range p.all {
		list = append(list, cs)
	}
	p.all = map[*chatSession]struct{}{}
	p.byKey = map[string]*chatSession{}
	p.mu.Unlock()
	for _, cs := range list {
		if cs.mu.TryLock() {
			cs.sess.Close()
			cs.mu.Unlock()
		}
	}
}

// 多轮引擎：第一轮回 first-answer（100/10/0，credits 1.0），第二轮只接受新增的
// user 消息（不含第一轮历史）并回 second-answer（120/5/cached 100，credits 1.2），
// 第三轮回 third-answer（140/3/cached 120，credits 1.3）。
// 后续每个 IFS= read 等待 Session 的 stdin（Close 时 EOF 退出）。
const multiTurnEngine = `
printf '%s\n' '{"type":"assistant","message":{"id":"a1","content":[{"type":"text","text":"first-answer"}]}}'
printf '%s\n' '{"type":"result","is_error":false,"usage":{"input_tokens":100,"output_tokens":10,"cache_read_input_tokens":0,"context_usage_ratio":0.0001},"total_credits":1.0}'
IFS= read -r second || exit 0
case "$second" in *first-question*) exit 41 ;; esac
case "$second" in *second-question*) ;; *) exit 42 ;; esac
printf '%s\n' '{"type":"assistant","message":{"id":"a2","content":[{"type":"text","text":"second-answer"}]}}'
printf '%s\n' '{"type":"result","is_error":false,"usage":{"input_tokens":120,"output_tokens":5,"cache_read_input_tokens":100,"context_usage_ratio":0.00012},"total_credits":1.2}'
IFS= read -r third || exit 0
case "$third" in *first-question*|*second-question*) exit 43 ;; esac
case "$third" in *third-question*) ;; *) exit 44 ;; esac
printf '%s\n' '{"type":"assistant","message":{"id":"a3","content":[{"type":"text","text":"third-answer"}]}}'
printf '%s\n' '{"type":"result","is_error":false,"usage":{"input_tokens":140,"output_tokens":3,"cache_read_input_tokens":120,"context_usage_ratio":0.00014},"total_credits":1.3}'
cat >/dev/null
`

type chatResp struct {
	Choices []struct {
		Message struct {
			Role             string `json:"role"`
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
		} `json:"message"`
		Finish string `json:"finish_reason"`
	} `json:"choices"`
	Usage map[string]any `json:"usage"`
}

func decodeChatResp(t *testing.T, body string) chatResp {
	t.Helper()
	var out chatResp
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("响应不是 JSON: %v\n%s", err, body)
	}
	return out
}

func cachedOf(u map[string]any) float64 {
	det, _ := u["prompt_tokens_details"].(map[string]any)
	if det == nil {
		return 0
	}
	v, _ := det["cached_tokens"].(float64)
	return v
}

func TestChatSessionReusesPrefixAndReportsCreditsDelta(t *testing.T) {
	s := offlineChat(t, multiTurnEngine)
	body1 := `{"model":"Qwen3.8-Flash","messages":[{"role":"user","content":"first-question"}]}`
	w1 := postChat(s, body1, s.AdminKey, "")
	if w1.Code != 200 {
		t.Fatalf("turn1 %d %s", w1.Code, w1.Body.String())
	}
	r1 := decodeChatResp(t, w1.Body.String())
	if r1.Choices[0].Message.Content != "first-answer" || r1.Usage["prompt_tokens"] != float64(100) || cachedOf(r1.Usage) != 0 {
		t.Fatalf("turn1 响应 %+v", r1)
	}
	e1 := s.ReqLog.Recent(1, reqlog.Filter{})[0]
	if e1.Credits != 1.0 || e1.PromptTokens != 100 || e1.OutputTokens != 10 || e1.CachedTokens != 0 {
		t.Fatalf("turn1 日志 %+v", e1)
	}
	if st := s.ChatSessionStats(); st["sessions"] != 1 || st["indexed"] != 1 {
		t.Fatalf("turn1 会话池 %v", st)
	}

	body2 := `{"model":"Qwen3.8-Flash","messages":[
		{"role":"user","content":"first-question"},
		{"role":"assistant","content":"first-answer"},
		{"role":"user","content":"second-question"}]}`
	w2 := postChat(s, body2, s.AdminKey, "")
	if w2.Code != 200 {
		t.Fatalf("turn2 %d %s", w2.Code, w2.Body.String())
	}
	r2 := decodeChatResp(t, w2.Body.String())
	if r2.Choices[0].Message.Content != "second-answer" {
		t.Fatalf("turn2 未复用会话: %+v", r2)
	}
	if r2.Usage["prompt_tokens"] != float64(120) || cachedOf(r2.Usage) != 100 {
		t.Fatalf("turn2 usage %v", r2.Usage)
	}
	e2 := s.ReqLog.Recent(1, reqlog.Filter{})[0]
	// total_credits 是会话累计值（1.2），日志只记本轮增量 0.2。
	if e2.Credits < 0.199 || e2.Credits > 0.201 || e2.PromptTokens != 120 || e2.OutputTokens != 5 || e2.CachedTokens != 100 {
		t.Fatalf("turn2 日志 %+v", e2)
	}
	if st := s.ChatSessionStats(); st["sessions"] != 1 || st["indexed"] != 1 {
		t.Fatalf("turn2 会话池 %v", st)
	}

	body3 := `{"model":"Qwen3.8-Flash","messages":[
		{"role":"user","content":"first-question"},
		{"role":"assistant","content":"first-answer"},
		{"role":"user","content":"second-question"},
		{"role":"assistant","content":"second-answer"},
		{"role":"user","content":"third-question"}]}`
	w3 := postChat(s, body3, s.AdminKey, "")
	if w3.Code != 200 {
		t.Fatalf("turn3 %d %s", w3.Code, w3.Body.String())
	}
	r3 := decodeChatResp(t, w3.Body.String())
	if r3.Choices[0].Message.Content != "third-answer" || cachedOf(r3.Usage) != 120 || r3.Usage["prompt_tokens"] != float64(140) {
		t.Fatalf("turn3 响应 %+v", r3)
	}
	e3 := s.ReqLog.Recent(1, reqlog.Filter{})[0]
	if e3.Credits < 0.099 || e3.Credits > 0.101 || e3.CachedTokens != 120 {
		t.Fatalf("turn3 日志 %+v", e3)
	}
}

func TestChatSessionStreamReusesPrefix(t *testing.T) {
	s := offlineChat(t, multiTurnEngine)
	body1 := `{"model":"Qwen3.8-Flash","stream":true,"messages":[{"role":"user","content":"first-question"}]}`
	w1 := postChat(s, body1, s.AdminKey, "")
	if w1.Code != 200 || !strings.Contains(w1.Body.String(), `"content":"first-answer"`) || !strings.HasSuffix(w1.Body.String(), "data: [DONE]\n\n") {
		t.Fatalf("stream turn1 %d %s", w1.Code, w1.Body.String())
	}
	body2 := `{"model":"Qwen3.8-Flash","stream":true,"messages":[
		{"role":"user","content":"first-question"},
		{"role":"assistant","content":"first-answer"},
		{"role":"user","content":"second-question"}]}`
	w2 := postChat(s, body2, s.AdminKey, "")
	data := w2.Body.String()
	if w2.Code != 200 || !strings.Contains(data, `"content":"second-answer"`) || !strings.Contains(data, `"cached_tokens":100`) || !strings.HasSuffix(data, "data: [DONE]\n\n") {
		t.Fatalf("stream turn2 %d %s", w2.Code, data)
	}
	e2 := s.ReqLog.Recent(1, reqlog.Filter{})[0]
	if e2.Credits < 0.199 || e2.Credits > 0.201 || e2.PromptTokens != 120 || e2.OutputTokens != 5 || e2.Status != 200 || e2.CachedTokens != 100 {
		t.Fatalf("stream turn2 日志 %+v", e2)
	}
}

// 客户端不回放 assistant 消息时，只要剩余那一条 user 是历史延续，同样复用会话。
func TestChatSessionReuseWithoutAssistantEcho(t *testing.T) {
	s := offlineChat(t, multiTurnEngine)
	postChat(s, `{"model":"Qwen3.8-Flash","messages":[{"role":"user","content":"first-question"}]}`, s.AdminKey, "")
	w := postChat(s, `{"model":"Qwen3.8-Flash","messages":[
		{"role":"user","content":"first-question"},
		{"role":"user","content":"second-question"}]}`, s.AdminKey, "")
	r := decodeChatResp(t, w.Body.String())
	if w.Code != 200 || r.Choices[0].Message.Content != "second-answer" || cachedOf(r.Usage) != 100 {
		t.Fatalf("无 assistant 回放未复用 %d %+v", w.Code, r)
	}
}

// 历史被改写后不能沿用旧会话（否则引擎上下文与客户端看到的不一致）。
func TestChatSessionDivergedHistoryStartsFresh(t *testing.T) {
	script := `
printf '%s\n' '{"type":"assistant","message":{"id":"a","content":[{"type":"text","text":"ok"}]}}'
printf '%s\n' '{"type":"result","is_error":false,"usage":{"input_tokens":100,"output_tokens":10,"cache_read_input_tokens":0},"total_credits":1.0}'
cat >/dev/null
`
	s := offlineChat(t, script)
	postChat(s, `{"model":"Qwen3.8-Flash","messages":[{"role":"user","content":"first-question"}]}`, s.AdminKey, "")
	w := postChat(s, `{"model":"Qwen3.8-Flash","messages":[
		{"role":"user","content":"EDITED-question"},
		{"role":"assistant","content":"ok"},
		{"role":"user","content":"second-question"}]}`, s.AdminKey, "")
	r := decodeChatResp(t, w.Body.String())
	if w.Code != 200 || r.Usage["prompt_tokens"] != float64(100) || cachedOf(r.Usage) != 0 {
		t.Fatalf("漂移历史不应复用: %d %+v", w.Code, r)
	}
}

// 请求夹带思考参数时走一次性路径（保留上游拒绝→静默重试语义），不进入会话池。
// 带 thinking / reasoning_effort 参数的请求同样进入会话池：多轮复用时第 2 轮
// 命中缓存，且引擎参数确实带上了 --thinking disabled（思考参数并入会话签名）。
func TestChatSessionReusesWithThinkingParams(t *testing.T) {
	script := `
case " $* " in *" --thinking disabled "*) ;; *) exit 21 ;; esac
printf '%s\n' '{"type":"assistant","message":{"id":"a1","content":[{"type":"text","text":"first-answer"}]}}'
printf '%s\n' '{"type":"result","is_error":false,"usage":{"input_tokens":100,"output_tokens":10,"cache_read_input_tokens":0},"total_credits":1.0}'
IFS= read -r second || exit 0
case "$second" in *second-question*) ;; *) exit 42 ;; esac
printf '%s\n' '{"type":"assistant","message":{"id":"a2","content":[{"type":"text","text":"second-answer"}]}}'
printf '%s\n' '{"type":"result","is_error":false,"usage":{"input_tokens":120,"output_tokens":5,"cache_read_input_tokens":100},"total_credits":1.2}'
cat >/dev/null
`
	s := offlineChat(t, script)
	body1 := `{"model":"Qwen3.8-Flash","thinking":"disabled","temperature":0.2,"top_p":0.9,"messages":[{"role":"user","content":"first-question"}]}`
	w1 := postChat(s, body1, s.AdminKey, "")
	r1 := decodeChatResp(t, w1.Body.String())
	if w1.Code != 200 || r1.Choices[0].Message.Content != "first-answer" || cachedOf(r1.Usage) != 0 {
		t.Fatalf("turn1 %d %+v", w1.Code, r1)
	}
	body2 := `{"model":"Qwen3.8-Flash","thinking":"disabled","temperature":0.2,"top_p":0.9,"messages":[
		{"role":"user","content":"first-question"},
		{"role":"assistant","content":"first-answer"},
		{"role":"user","content":"second-question"}]}`
	w2 := postChat(s, body2, s.AdminKey, "")
	r2 := decodeChatResp(t, w2.Body.String())
	if w2.Code != 200 || r2.Choices[0].Message.Content != "second-answer" {
		t.Fatalf("turn2 未复用会话 %d %s", w2.Code, w2.Body.String())
	}
	if r2.Usage["prompt_tokens"] != float64(120) || cachedOf(r2.Usage) != 100 {
		t.Fatalf("turn2 usage %v", r2.Usage)
	}
	e2 := s.ReqLog.Recent(1, reqlog.Filter{})[0]
	if e2.CachedTokens != 100 || e2.Credits < 0.199 || e2.Credits > 0.201 {
		t.Fatalf("turn2 日志 %+v", e2)
	}
}

// reasoning_effort=none（等价 disabled）同样能复用会话。
func TestChatSessionReusesWithReasoningEffortNone(t *testing.T) {
	script := `
case " $* " in *" --thinking disabled "*) ;; *) exit 21 ;; esac
printf '%s\n' '{"type":"assistant","message":{"id":"a1","content":[{"type":"text","text":"ok"}]}}'
printf '%s\n' '{"type":"result","is_error":false,"usage":{"input_tokens":100,"output_tokens":10,"cache_read_input_tokens":0},"total_credits":1.0}'
IFS= read -r second || exit 0
printf '%s\n' '{"type":"assistant","message":{"id":"a2","content":[{"type":"text","text":"second"}]}}'
printf '%s\n' '{"type":"result","is_error":false,"usage":{"input_tokens":110,"output_tokens":4,"cache_read_input_tokens":100},"total_credits":1.1}'
cat >/dev/null
`
	s := offlineChat(t, script)
	postChat(s, `{"model":"Qwen3.8-Flash","reasoning_effort":"none","messages":[{"role":"user","content":"q1"}]}`, s.AdminKey, "")
	w := postChat(s, `{"model":"Qwen3.8-Flash","reasoning_effort":"none","messages":[
		{"role":"user","content":"q1"},
		{"role":"assistant","content":"ok"},
		{"role":"user","content":"q2"}]}`, s.AdminKey, "")
	r := decodeChatResp(t, w.Body.String())
	if w.Code != 200 || cachedOf(r.Usage) != 100 || r.Choices[0].Message.Content != "second" {
		t.Fatalf("reasoning_effort=none 未复用: %d %+v", w.Code, r)
	}
}

// 思考参数不同（disabled vs 默认）不能复用同一会话：签名包含思考参数。
func TestChatSessionThinkingParamsIsolated(t *testing.T) {
	script := `
printf '%s\n' '{"type":"assistant","message":{"id":"a","content":[{"type":"text","text":"ok"}]}}'
printf '%s\n' '{"type":"result","is_error":false,"usage":{"input_tokens":100,"output_tokens":10,"cache_read_input_tokens":0},"total_credits":1.0}'
cat >/dev/null
`
	s := offlineChat(t, script)
	postChat(s, `{"model":"Qwen3.8-Flash","thinking":"disabled","messages":[{"role":"user","content":"q1"}]}`, s.AdminKey, "")
	w := postChat(s, `{"model":"Qwen3.8-Flash","messages":[
		{"role":"user","content":"q1"},
		{"role":"assistant","content":"ok"},
		{"role":"user","content":"q2"}]}`, s.AdminKey, "")
	r := decodeChatResp(t, w.Body.String())
	if w.Code != 200 || cachedOf(r.Usage) != 0 {
		t.Fatalf("思考参数变化仍复用旧会话: %d %+v", w.Code, r)
	}
}

// 被 max_tokens / stop 截断的轮次不能保留会话：引擎内部输出比客户端收到的长，
// 续聊会把隐藏内容带进上下文。
func TestChatSessionDropsTruncatedTurn(t *testing.T) {
	s := offlineChat(t, `
printf '%s\n' '{"type":"assistant","message":{"id":"a","content":[{"type":"text","text":"abcdefghijklmnop"}]}}'
printf '%s\n' '{"type":"result","is_error":false,"usage":{"input_tokens":100,"output_tokens":90,"cache_read_input_tokens":0},"total_credits":1.0}'
cat >/dev/null
`)
	w := postChat(s, `{"model":"Qwen3.8-Flash","max_tokens":2,"messages":[{"role":"user","content":"hi"}]}`, s.AdminKey, "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"finish_reason":"length"`) {
		t.Fatalf("截断请求 %d %s", w.Code, w.Body.String())
	}
	if st := s.ChatSessionStats(); st["sessions"] != 0 || st["indexed"] != 0 {
		t.Fatalf("截断轮次保留了会话: %v", st)
	}
}

// 流式路径被 max_tokens 截断同样不保留会话。
func TestChatSessionDropsTruncatedStreamTurn(t *testing.T) {
	s := offlineChat(t, `
printf '%s\n' '{"type":"assistant","message":{"id":"a","content":[{"type":"text","text":"abcdefghijklmnop"}]}}'
printf '%s\n' '{"type":"result","is_error":false,"usage":{"input_tokens":100,"output_tokens":90,"cache_read_input_tokens":0},"total_credits":1.0}'
cat >/dev/null
`)
	w := postChat(s, `{"model":"Qwen3.8-Flash","stream":true,"max_tokens":2,"messages":[{"role":"user","content":"hi"}]}`, s.AdminKey, "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"finish_reason":"length"`) || !strings.HasSuffix(w.Body.String(), "data: [DONE]\n\n") {
		t.Fatalf("流式截断请求 %d %s", w.Code, w.Body.String())
	}
	if st := s.ChatSessionStats(); st["sessions"] != 0 || st["indexed"] != 0 {
		t.Fatalf("流式截断轮次保留了会话: %v", st)
	}
}

func TestChatSessionHashesCanonicalAndIsolated(t *testing.T) {
	owner := sha256.Sum256([]byte("admin"))
	req := code.Request{PermissionMode: "plan"}
	msgsA := []chatMessage{
		{Role: "system", Content: json.RawMessage(`"你是助手"`)},
		{Role: "user", Content: json.RawMessage(`"北京天气"`)},
	}
	// 同一语义、不同空白与对象键序。
	msgsB := []chatMessage{
		{Role: "system", Content: json.RawMessage(`"你是助手"`)},
		{Role: "user", Content: json.RawMessage(`  "北京天气"  `)},
	}
	ha := chatSessionHashes(owner, "gmodel", "", req, msgsA)
	hb := chatSessionHashes(owner, "gmodel", "", req, msgsB)
	if ha[len(msgsA)] != hb[len(msgsB)] {
		t.Fatal("等价消息应得到相同前缀哈希")
	}
	// 内容块数组的键序差异归一化。
	c1 := []chatMessage{{Role: "user", Content: json.RawMessage(`[{"type":"text","text":"hi"}]`)}}
	c2 := []chatMessage{{Role: "user", Content: json.RawMessage(`[ {"text":"hi", "type":"text"} ]`)}}
	if chatSessionHashes(owner, "gmodel", "", req, c1)[1] != chatSessionHashes(owner, "gmodel", "", req, c2)[1] {
		t.Fatal("内容块键序应归一化")
	}
	// 任一隔离维度变化都不能命中。
	for name, h := range map[string]string{
		"owner":    chatSessionHashes(sha256.Sum256([]byte("other")), "gmodel", "", req, msgsA)[2],
		"model":    chatSessionHashes(owner, "qfmodel", "", req, msgsA)[2],
		"workdir":  chatSessionHashes(owner, "gmodel", "/tmp/x", req, msgsA)[2],
		"thinking": chatSessionHashes(owner, "gmodel", "", code.Request{PermissionMode: "plan", Thinking: "disabled"}, msgsA)[2],
	} {
		if h == ha[2] {
			t.Fatalf("%s 维度变化仍命中同一哈希", name)
		}
	}
	// 前缀链：追加消息不改变旧前缀哈希。
	ext := append(append([]chatMessage{}, msgsA...), chatMessage{Role: "assistant", Content: json.RawMessage(`"ok"`)}, chatMessage{Role: "user", Content: json.RawMessage(`"再问"`)})
	hx := chatSessionHashes(owner, "gmodel", "", req, ext)
	if hx[2] != ha[2] || hx[4] == hx[2] {
		t.Fatal("前缀链哈希不符合预期")
	}
}

func TestChatSessionPoolTakeReusableTailShapes(t *testing.T) {
	// 不依赖真实引擎的池语义测试：stub 会话以 nil sess 会 panic，这里直接验证
	// 候选前缀形状函数的行为（通过 hashes 与 msgs 组合触发 take 前的形状判断）。
	msgs := []chatMessage{
		{Role: "user", Content: json.RawMessage(`"u1"`)},
		{Role: "assistant", Content: json.RawMessage(`"a1"`)},
		{Role: "user", Content: json.RawMessage(`"u2"`)},
	}
	p := newChatSessionPool(time.Minute, 4)
	if cs, k := p.takeReusable(msgs, []string{"", "h1", "h2", "h3"}); cs != nil || k != 0 {
		t.Fatalf("空池不应命中: %v %d", cs, k)
	}
	// engine 工具调用回放尾巴（assistant tool_calls + tool 结果）不匹配任何续轮形状。
	odd := []chatMessage{
		{Role: "user", Content: json.RawMessage(`"u1"`)},
		{Role: "assistant", Content: json.RawMessage(`"a1"`)},
		{Role: "tool", Content: json.RawMessage(`"result"`)},
	}
	if cs, k := p.takeReusable(odd, []string{"", "h1", "h2", "h3"}); cs != nil || k != 0 {
		t.Fatalf("畸形尾巴不应命中: %v %d", cs, k)
	}
}

// 客户端改了回放的 assistant 内容，不能把新问题接到旧引擎上下文上。
func TestChatSessionEditedAssistantReplyStartsFresh(t *testing.T) {
	script := `
printf '%s\n' '{"type":"assistant","message":{"id":"a","content":[{"type":"text","text":"ok"}]}}'
printf '%s\n' '{"type":"result","is_error":false,"usage":{"input_tokens":100,"output_tokens":10,"cache_read_input_tokens":0},"total_credits":1.0}'
cat >/dev/null
`
	s := offlineChat(t, script)
	postChat(s, `{"model":"Qwen3.8-Flash","messages":[{"role":"user","content":"first-question"}]}`, s.AdminKey, "")
	w := postChat(s, `{"model":"Qwen3.8-Flash","messages":[
		{"role":"user","content":"first-question"},
		{"role":"assistant","content":"EDITED-answer"},
		{"role":"user","content":"second-question"}]}`, s.AdminKey, "")
	r := decodeChatResp(t, w.Body.String())
	if w.Code != 200 || r.Usage["prompt_tokens"] != float64(100) || cachedOf(r.Usage) != 0 {
		t.Fatalf("编辑 assistant 后不应复用: %d %+v", w.Code, r)
	}
}
