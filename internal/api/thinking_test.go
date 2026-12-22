package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/rsfree/sophteam2api/internal/code"
)

// reasoning_effort=none 等价于关闭思考（thinking=disabled）；未知档位仍然报错。
func TestParseThinkReasoningEffortNone(t *testing.T) {
	str := func(s string) *string { return &s }
	spec, err := parseThink(&chatRequest{ReasoningEffort: str("none")})
	if err != nil || spec != (thinkSpec{Mode: "disabled"}) {
		t.Fatalf("none = %+v, %v", spec, err)
	}
	spec, err = parseThink(&chatRequest{ReasoningEffort: str("NONE")})
	if err != nil || spec.Mode != "disabled" {
		t.Fatalf("大写 none = %+v, %v", spec, err)
	}
	// 与显式 thinking 同时出现时 thinking 更明确：disabled 优先于 effort
	if spec, err = parseThink(&chatRequest{ReasoningEffort: str("high"), Thinking: json.RawMessage(`"disabled"`)}); err != nil || spec != (thinkSpec{Mode: "disabled"}) {
		t.Fatalf("disabled+effort = %+v, %v", spec, err)
	}
	if _, err = parseThink(&chatRequest{ReasoningEffort: str("bogus")}); err == nil {
		t.Fatal("未知 reasoning_effort 应报错")
	}
}

// 实测拒绝 disabled 的模型别名静态表 + 动态学习缓存。
func TestThinkingRejectedTableAndCache(t *testing.T) {
	s := &Server{}
	for _, alias := range []string{"mmodel", "mmodel_latest", "gmodel_latest", "smodel", "cmodel"} {
		req := code.Request{Thinking: "disabled"}
		if !s.dropUnsupportedThinking(alias, &req) || hasThinkingParams(req) {
			t.Fatalf("%s 应静默忽略 disabled: %+v", alias, req)
		}
	}
	// 其他模式不忽略；未学习的别名不忽略
	req := code.Request{Thinking: "adaptive"}
	if s.dropUnsupportedThinking("mmodel", &req) || req.Thinking != "adaptive" {
		t.Fatalf("adaptive 不应被忽略: %+v", req)
	}
	req = code.Request{Thinking: "disabled"}
	if s.dropUnsupportedThinking("gmodel", &req) || req.Thinking != "disabled" {
		t.Fatalf("未学习模型不应预先忽略: %+v", req)
	}
	s.markThinkingRejected("gmodel")
	if !s.thinkingRejected("gmodel") {
		t.Fatal("动态学习未生效")
	}
	if req = (code.Request{Thinking: "disabled"}); !s.dropUnsupportedThinking("gmodel", &req) {
		t.Fatalf("学习后应忽略 disabled: %+v", req)
	}
	// 新增/未知别名写入动态缓存后不污染其他 Server 实例
	other := &Server{}
	if other.thinkingRejected("gmodel") {
		t.Fatal("缓存不应跨 Server 共享")
	}
}

// 结果事件：error_code=500 + "The model service rejected this request." 标记 Rejected。
func TestParseEngineUpstreamRejected(t *testing.T) {
	evs := parseEngine([]byte(`{"type":"result","is_error":true,"error_code":500,"errors":["The model service rejected this request. Please check the request and try again."],"usage":{"input_tokens":0,"output_tokens":0}}`))
	if len(evs) != 1 || evs[0].Kind != "error" || !evs[0].Rejected {
		t.Fatalf("events = %+v", evs)
	}
	// 其他 is_error 不标记
	evs = parseEngine([]byte(`{"type":"result","is_error":true,"error_code":500,"errors":["boom"],"usage":{"input_tokens":0,"output_tokens":0}}`))
	if len(evs) != 1 || evs[0].Rejected {
		t.Fatalf("非拒绝错误不应标记: %+v", evs)
	}
}

// 在测试服务器的目录里补上 MiniMax 模型。
func withMiniMaxCatalog(t *testing.T, s *Server) {
	t.Helper()
	catalogMu.Lock()
	defer catalogMu.Unlock()
	entry := catalogBySrv[s]
	if entry == nil {
		entry = &catalogEntry{at: time.Now()}
		catalogBySrv[s] = entry
	}
	entry.models = append([]code.Model{}, testCatalog()...)
	entry.models = append(entry.models,
		code.Model{Value: "mmodel_latest", DisplayName: "MiniMax-M4", PriceFactor: 0.2},
		code.Model{Value: "mmodel", DisplayName: "MiniMax-M3.1-Flash", PriceFactor: 0.1},
	)
}

// 已知模型（MiniMax-M4）：disabled 在网关侧静默忽略，引擎参数里没有 --thinking，
// 响应为正常 200（正文 + 思考）。
func TestMiniMaxDisabledIgnoredSilently(t *testing.T) {
	body := `case " $* " in
 *" --thinking"*) exit 11 ;;
esac
printf '%s\n' '{"type":"assistant","message":{"id":"m1","content":[{"type":"thinking","thinking":"再想想"},{"type":"text","text":"正常回答"}]}}'
printf '%s\n' '{"type":"result","usage":{"input_tokens":12,"output_tokens":3}}'
`
	s := offlineChat(t, body)
	withMiniMaxCatalog(t, s)
	for _, reqBody := range []string{
		`{"model":"MiniMax-M4","thinking":"disabled","messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"mmodel_latest","thinking":{"type":"disabled","budget_tokens":2048},"messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"MiniMax-M4","reasoning_effort":"none","messages":[{"role":"user","content":"hi"}]}`,
	} {
		w := postChat(s, reqBody, s.AdminKey, "")
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"content":"正常回答"`) || !strings.Contains(w.Body.String(), `"reasoning_content":"再想想"`) {
			t.Fatalf("disabled 应静默成功: %d %s", w.Code, w.Body.String())
		}
	}
}

// 未学习的模型（gmodel）：首轮被上游拒绝后自动去掉思考参数重试一次；
// 流式对客户端透明（无错误帧、无错误文案），并记住模型使后续请求直接忽略。
func TestThinkingRejectedStreamRetryTransparent(t *testing.T) {
	script := `m="$0.retried"
if [ -f "$m" ]; then
case " $* " in
 *" --thinking"*) exit 12 ;;
esac
printf '%s\n' '{"type":"assistant","message":{"id":"m2","content":[{"type":"text","text":"重试后的正文"}]}}'
printf '%s\n' '{"type":"result","usage":{"input_tokens":12,"output_tokens":3}}'
else
: > "$m"
case " $* " in
 *" --thinking disabled"*) ;;
 *) exit 13 ;;
esac
printf '%s\n' '{"type":"assistant","message":{"id":"r1","content":[{"type":"text","text":"The model service rejected this request. Please check the request and try again."}]}}'
printf '%s\n' '{"type":"result","is_error":true,"error_code":500,"errors":["The model service rejected this request. Please check the request and try again."],"usage":{"input_tokens":0,"output_tokens":0}}'
fi
`
	s := offlineChat(t, script)
	w := postChat(s, `{"stream":true,"thinking":"disabled","messages":[{"role":"user","content":"hi"}]}`, s.AdminKey, "")
	out := w.Body.String()
	if w.Code != http.StatusOK || !strings.Contains(out, "重试后的正文") || !strings.Contains(out, `"finish_reason":"stop"`) {
		t.Fatalf("流式重试失败: %d %s", w.Code, out)
	}
	if strings.Contains(out, "The model service rejected") || strings.Contains(out, "stream_interrupted") || strings.Contains(out, `"error"`) {
		t.Fatalf("流式重试不应暴露错误: %s", out)
	}
	if !s.thinkingRejected("gmodel") {
		t.Fatal("重试后应记住该模型")
	}
	// 第二次请求：直接忽略 disabled，不再触发重试（脚本 exit 12 守卫 --thinking）
	w2 := postChat(s, `{"thinking":"disabled","messages":[{"role":"user","content":"hi"}]}`, s.AdminKey, "")
	if w2.Code != http.StatusOK || !strings.Contains(w2.Body.String(), "重试后的正文") {
		t.Fatalf("二次请求应直接成功: %d %s", w2.Code, w2.Body.String())
	}
}

// 非流式同样透明重试：返回 200 正常响应，用量取重试那次。
func TestThinkingRejectedNonStreamRetry(t *testing.T) {
	script := `m="$0.retried"
if [ -f "$m" ]; then
case " $* " in
 *" --thinking"*) exit 12 ;;
esac
printf '%s\n' '{"type":"assistant","message":{"id":"m2","content":[{"type":"text","text":"非流重试成功"}]}}'
printf '%s\n' '{"type":"result","usage":{"input_tokens":12,"output_tokens":3}}'
else
: > "$m"
case " $* " in
 *" --thinking disabled"*) ;;
 *) exit 13 ;;
esac
printf '%s\n' '{"type":"assistant","message":{"id":"r1","content":[{"type":"text","text":"The model service rejected this request. Please check the request and try again."}]}}'
printf '%s\n' '{"type":"result","is_error":true,"error_code":500,"errors":["The model service rejected this request. Please check the request and try again."],"usage":{"input_tokens":0,"output_tokens":0}}'
fi
`
	s := offlineChat(t, script)
	w := postChat(s, `{"thinking":"disabled","messages":[{"role":"user","content":"hi"}]}`, s.AdminKey, "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"content":"非流重试成功"`) || !strings.Contains(w.Body.String(), `"prompt_tokens":12`) {
		t.Fatalf("非流重试响应异常: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "The model service rejected") {
		t.Fatalf("错误文案泄漏: %s", w.Body.String())
	}
}

// 工具协商路径：首轮 disabled 被上游拒绝也静默去掉思考参数重建会话并成功。
func TestToolThinkingRejectedRetriesWithoutDisabled(t *testing.T) {
	script := `case " $* " in
 *" --thinking disabled"*)
   printf '%s\n' '{"type":"assistant","message":{"id":"r1","content":[{"type":"text","text":"The model service rejected this request. Please check the request and try again."}]}}'
   printf '%s\n' '{"type":"result","is_error":true,"error_code":500,"errors":["The model service rejected this request. Please check the request and try again."],"usage":{"input_tokens":0,"output_tokens":0}}'
   ;;
 *)
   case " $* " in
    *" --thinking"*) exit 12 ;;
   esac
   printf '%s\n' '{"type":"assistant","message":{"id":"t2","content":[{"type":"text","text":"工具路径重试成功"}]}}'
   printf '%s\n' '{"type":"result","usage":{"input_tokens":12,"output_tokens":3}}'
   ;;
esac
`
	s := offlineChat(t, script)
	w := postChat(s, `{"tools":[{"type":"function","function":{"name":"echo"}}],"thinking":"disabled","messages":[{"role":"user","content":"hi"}]}`, s.AdminKey, "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"content":"工具路径重试成功"`) {
		t.Fatalf("工具路径重试失败: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "The model service rejected") {
		t.Fatalf("工具路径泄漏错误文案: %s", w.Body.String())
	}
	if !s.thinkingRejected("gmodel") {
		t.Fatal("工具路径重试后应记住该模型")
	}
}
