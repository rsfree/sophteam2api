package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestFlattenMessagesFoldsToolResults(t *testing.T) {
	msgs := []chatMessage{
		{Role: "system", Content: json.RawMessage(`"你是助手"`)},
		{Role: "user", Content: json.RawMessage(`"北京天气"`)},
		{Role: "assistant", Content: json.RawMessage(`[{"type":"text","text":"我查一下"}]`)},
		{Role: "tool", Content: json.RawMessage(`"晴 25C"`)},
	}
	out, err := flattenMessages(msgs)
	if err != nil {
		t.Fatalf("flatten: %v", err)
	}
	for _, want := range []string{"系统指令：你是助手", "用户：北京天气", "助手：我查一下", "（工具返回：晴 25C）"} {
		if !strings.Contains(out, want) {
			t.Fatalf("缺少 %q，实际：%s", want, out)
		}
	}
	if strings.Contains(out, "tool_calls") {
		t.Fatal("不得伪造 tool_calls")
	}
}

func TestFlattenMessagesRejectsUnknownRole(t *testing.T) {
	if _, err := flattenMessages([]chatMessage{{Role: "wizard", Content: json.RawMessage(`"x"`)}}); err == nil {
		t.Fatal("未知角色应报错")
	}
}

func TestParseEngineEvent(t *testing.T) {
	cases := []struct {
		name string
		in   string
		kind string
		text string
	}{
		{"assistant 文本", `{"type":"assistant","message":{"content":[{"type":"thinking","thinking":"x"},{"type":"text","text":"答案"}]}}`, "text", "答案"},
		{"只有思考", `{"type":"assistant","message":{"content":[{"type":"thinking","thinking":"x"}]}}`, "", ""},
		{"成功终态", `{"type":"result","subtype":"success","is_error":false}`, "result", ""},
		{"拒答 406", `{"type":"result","is_error":true,"error_code":406}`, "refused", ""},
		{"其他错误", `{"type":"result","is_error":true,"error_code":500}`, "error", ""},
		{"非 JSON", `oops`, "", ""},
	}
	for _, c := range cases {
		ev := parseEngine([]byte(c.in))
		if ev.Kind != c.kind || ev.Text != c.text {
			t.Errorf("%s: got (%q,%q)，期望 (%q,%q)", c.name, ev.Kind, ev.Text, c.kind, c.text)
		}
	}
}

func TestPublicErrorEnvelopeHasFourKeys(t *testing.T) {
	rec := httptest.NewRecorder()
	writePublicError(rec, http.StatusBadRequest, "invalid_request_error", "invalid_request", msgInvalid)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 %d", rec.Code)
	}
	var body map[string]map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析: %v", err)
	}
	inner, ok := body["error"]
	if !ok {
		t.Fatal("缺少 error")
	}
	if len(inner) != 4 {
		t.Fatalf("error 必须是四键，实际 %d: %v", len(inner), inner)
	}
	for _, k := range []string{"message", "type", "param", "code"} {
		if _, ok := inner[k]; !ok {
			t.Fatalf("缺少 %s", k)
		}
	}
	if inner["param"] != nil {
		t.Fatal("param 必须为 null")
	}
	if strings.Contains(inner["message"].(string), "upstream") {
		t.Fatal("message 不得回显上游")
	}
}

func TestCollectCompletionRequiresTerminal(t *testing.T) {
	// 只有正文没有 result：必须报中断，不得伪造 stop。
	events := make(chan []byte, 2)
	errs := make(chan error, 1)
	events <- []byte(`{"type":"assistant","message":{"content":[{"type":"text","text":"半句"}]}}`)
	close(events)
	errs <- nil
	if _, err := collectCompletion("p", events, errs); err != errInterrupted {
		t.Fatalf("期望 errInterrupted，实际 %v", err)
	}
}

func TestCollectCompletionSuccess(t *testing.T) {
	events := make(chan []byte, 3)
	errs := make(chan error, 1)
	events <- []byte(`{"type":"assistant","message":{"content":[{"type":"text","text":"1+1="}]}}`)
	events <- []byte(`{"type":"assistant","message":{"content":[{"type":"text","text":"2"}]}}`)
	events <- []byte(`{"type":"result","is_error":false}`)
	close(events)
	errs <- nil
	out, err := collectCompletion("p", events, errs)
	if err != nil || out.Content != "1+1=2" {
		t.Fatalf("got (%q,%v)", out.Content, err)
	}
	if out.Usage.PromptTokens == 0 || out.Usage.CompletionTokens == 0 {
		t.Fatalf("usage 应有估算值: %+v", out.Usage)
	}
}

func TestCollectCompletionFoldsOrphanToolResults(t *testing.T) {
	events := make(chan []byte, 2)
	errs := make(chan error, 1)
	events <- []byte(`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"missing","content":"孤儿输出"}]}}`)
	events <- []byte(`{"type":"result","is_error":false}`)
	close(events)
	errs <- nil
	close(errs)

	out, err := collectCompletion("prompt", events, errs)
	if err != nil {
		t.Fatalf("collect: %v", err)
	}
	if out.Content != "（工具返回：孤儿输出）" {
		t.Fatalf("孤儿结果未折叠为正文：%q", out.Content)
	}
	if len(out.ToolResults) != 0 {
		t.Fatalf("孤儿结果不得作为扩展结果返回：%+v", out.ToolResults)
	}
}

func TestChatStreamFoldsOrphanToolResults(t *testing.T) {
	events := make(chan []byte, 2)
	errs := make(chan error, 1)
	events <- []byte(`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"missing","content":"孤儿输出"}]}}`)
	events <- []byte(`{"type":"result","is_error":false}`)
	close(events)
	errs <- nil
	close(errs)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	(&Server{}).chatStream(rec, req, "model", "prompt", events, errs)
	body := rec.Body.String()
	if !strings.Contains(body, `"content":"（工具返回：孤儿输出）"`) {
		t.Fatalf("SSE 正文未包含折叠结果：%s", body)
	}
	if strings.Contains(body, `"tool_result"`) {
		t.Fatalf("孤儿结果不得下发扩展帧：%s", body)
	}
}

func TestChatStreamDeduplicatesToolUse(t *testing.T) {
	events := make(chan []byte, 3)
	errs := make(chan error, 1)
	toolUse := []byte(`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"call-1","name":"shell","input":{"cmd":"pwd"}}]}}`)
	events <- toolUse
	events <- toolUse
	events <- []byte(`{"type":"result","is_error":false}`)
	close(events)
	errs <- nil
	close(errs)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	(&Server{}).chatStream(rec, req, "model", "prompt", events, errs)
	body := rec.Body.String()
	if got := strings.Count(body, `"tool_calls"`); got != 1 {
		t.Fatalf("tool_calls 帧数 = %d，期望 1：%s", got, body)
	}
	if got := strings.Count(body, `"id":"call-1"`); got != 1 {
		t.Fatalf("重复 tool_use 被下发，id 出现 %d 次：%s", got, body)
	}
}

func TestTokenEstimateBounds(t *testing.T) {
	cases := []struct {
		name       string
		prompt     string
		completion string
		ratio      float64
		wantTotal  int
	}{
		{name: "ratio 为零", prompt: "prompt", ratio: 0},
		{name: "空内容", ratio: 0, wantTotal: 1},
		{name: "超大 ratio", prompt: "p", completion: "c", ratio: 1e300, wantTotal: maxEstimatedTokens},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			usage := tokenEstimate(tc.prompt, tc.completion, tc.ratio)
			total := usage.PromptTokens + usage.CompletionTokens
			if usage.PromptTokens < 0 || usage.CompletionTokens < 0 || total < 1 || total > maxEstimatedTokens {
				t.Fatalf("usage 超出边界：%+v", usage)
			}
			if tc.wantTotal > 0 && total != tc.wantTotal {
				t.Fatalf("total = %d，期望 %d", total, tc.wantTotal)
			}
			if tc.name == "ratio 为零" && (usage.PromptTokens == 0 || usage.CompletionTokens != 0) {
				t.Fatalf("ratio=0 应使用字符估算：%+v", usage)
			}
		})
	}
}

func TestChatStreamErrorAndDoneAreSentAtMostOnce(t *testing.T) {
	events := make(chan []byte, 3)
	errs := make(chan error, 1)
	events <- []byte(`{"type":"result","is_error":false}`)
	events <- []byte(`{"type":"result","is_error":true,"error_code":500}`)
	events <- []byte(`{"type":"result","is_error":true,"error_code":500}`)
	close(events)
	errs <- errEngine
	close(errs)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	(&Server{}).chatStream(rec, req, "model", "prompt", events, errs)
	body := rec.Body.String()
	if got := strings.Count(body, `"message":"`+msgUpstream+`"`); got != 1 {
		t.Fatalf("error 帧数 = %d，期望 1：%s", got, body)
	}
	if got := strings.Count(body, "data: [DONE]"); got != 1 {
		t.Fatalf("[DONE] 帧数 = %d，期望 1：%s", got, body)
	}
}
