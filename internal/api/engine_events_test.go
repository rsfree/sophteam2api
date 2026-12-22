package api

import (
	"encoding/json"
	"testing"
)

// modelUsage 是 token 的真值来源；顶层 usage 恒 0，只在缺失时兜底。
func TestSumModelUsage(t *testing.T) {
	var p resultProbe
	if err := json.Unmarshal([]byte(`{"modelUsage":{
		"gmodel":{"inputTokens":1113,"outputTokens":12,"cacheReadInputTokens":900}
	}}`), &p); err != nil {
		t.Fatal(err)
	}
	if got := sumModelUsage(p, func(i, o int) int { return i }); got != 1113 {
		t.Fatalf("input = %d，期望 1113", got)
	}
	if got := sumModelUsage(p, func(i, o int) int { return o }); got != 12 {
		t.Fatalf("output = %d，期望 12", got)
	}

	// 无 modelUsage 时回退到顶层 usage
	var q resultProbe
	if err := json.Unmarshal([]byte(`{"usage":{"input_tokens":50,"output_tokens":5}}`), &q); err != nil {
		t.Fatal(err)
	}
	if got := sumModelUsage(q, func(i, o int) int { return i }); got != 50 {
		t.Fatalf("回退 input = %d，期望 50", got)
	}
	if got := sumModelUsage(q, func(i, o int) int { return o }); got != 5 {
		t.Fatalf("回退 output = %d，期望 5", got)
	}

	// 全空 → 0（触发上游 usageMap 的估算回退）
	var r resultProbe
	if got := sumModelUsage(r, func(i, o int) int { return i }); got != 0 {
		t.Fatalf("空事件 input = %d，期望 0", got)
	}
}

// 思考块必须单独成事件，不能混进正文。
func TestParseEngineThinking(t *testing.T) {
	line := []byte(`{"type":"assistant","message":{"content":[
		{"type":"thinking","thinking":"先想一下"},
		{"type":"text","text":"答案"}]}}`)
	evs := parseEngine(line)
	if len(evs) != 2 {
		t.Fatalf("事件数 = %d，期望 2", len(evs))
	}
	if evs[0].Kind != "thinking" || evs[0].Text != "先想一下" {
		t.Fatalf("首事件应是想考块: %+v", evs[0])
	}
	if evs[1].Kind != "text" || evs[1].Text != "答案" {
		t.Fatalf("次事件应是正文: %+v", evs[1])
	}
}

// result 事件：开启 QODER_EXPOSE_TOKEN_USAGE 后 modelUsage 带真实 token（含缓存命中），
// 三个计数都要抽出来；缺 modelUsage 时回退顶层 usage 的同名字段。
func TestParseEngineResultTokens(t *testing.T) {
	line := []byte(`{"type":"result","subtype":"success","is_error":false,"total_credits":2.92702,"duration_ms":102,` +
		`"num_turns":2,"usage":{"input_tokens":34713,"output_tokens":42919,"cache_read_input_tokens":1664,"context_usage_ratio":0.033379},` +
		`"modelUsage":{"mmodel":{"inputTokens":34713,"outputTokens":42919,"cacheReadInputTokens":1664,"cacheCreationInputTokens":0,"costUSD":0}}}`)
	evs := parseEngine(line)
	if len(evs) != 1 || evs[0].Kind != "result" {
		t.Fatalf("events = %+v", evs)
	}
	ev := evs[0]
	if ev.InputTokens != 34713 || ev.OutputTokens != 42919 || ev.CacheReadTokens != 1664 {
		t.Fatalf("tokens = in %d out %d cache %d", ev.InputTokens, ev.OutputTokens, ev.CacheReadTokens)
	}
	if ev.NumTurns != 2 || ev.Ratio != 0.033379 {
		t.Fatalf("meta = %+v", ev)
	}

	// 无 modelUsage 时回退顶层 usage
	fallback := []byte(`{"type":"result","is_error":false,"usage":{"input_tokens":1285,"output_tokens":175,"cache_read_input_tokens":384}}`)
	evs2 := parseEngine(fallback)
	if len(evs2) != 1 || evs2[0].InputTokens != 1285 || evs2[0].OutputTokens != 175 || evs2[0].CacheReadTokens != 384 {
		t.Fatalf("回退 usage = %+v", evs2)
	}
}

// assistant 事件的 message.usage 抽成 usage 事件；全 0 的流式首帧不产生事件。
func TestParseEngineAssistantUsage(t *testing.T) {
	zero := []byte(`{"type":"assistant","message":{"content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":0,"output_tokens":0,"cache_read_input_tokens":0}}}`)
	if evs := parseEngine(zero); len(evs) != 1 || evs[0].Kind != "text" {
		t.Fatalf("全 0 usage 不应产生 usage 事件: %+v", evs)
	}
	line := []byte(`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"2","name":"mcp__client_tools__get_weather","input":{"city":"杭州"}}],"usage":{"input_tokens":1523,"output_tokens":35,"cache_read_input_tokens":128,"context_usage_ratio":0.001523,"credits":0.0221114}}}`)
	evs := parseEngine(line)
	var u *engineEventCompact
	for i := range evs {
		if evs[i].Kind == "usage" {
			u = &evs[i]
		}
	}
	if u == nil {
		t.Fatalf("缺少 usage 事件: %+v", evs)
	}
	if u.InputTokens != 1523 || u.OutputTokens != 35 || u.CacheReadTokens != 128 || u.Ratio != 0.001523 || u.Credits != 0.0221114 {
		t.Fatalf("usage 事件 = %+v", u)
	}
}

// 引擎在上游拒绝（如 MiniMax --thinking disabled）时会先发 synthetic 错误通知文本，
// 随后紧跟 is_error 的 result。通知不能当正文下发，否则流式会先吐错误文案再报错。
func TestParseEngineSuppressesErrorNotice(t *testing.T) {
	notice := `{"type":"assistant","message":{"id":"m1","content":[{"type":"text","text":"The model service rejected this request. Please check the request and try again."}]}}`
	if evs := parseEngine([]byte(notice)); len(evs) != 0 {
		t.Fatalf("错误通知不应产生正文事件: %+v", evs)
	}
	limit := `{"type":"assistant","message":{"id":"m2","content":[{"type":"text","text":"The model reached its output token limit and the response is incomplete. Please try again or break the task into smaller parts."}]}}`
	if evs := parseEngine([]byte(limit)); len(evs) != 0 {
		t.Fatalf("超限通知不应产生正文事件: %+v", evs)
	}
	// 正常文本（即使开头相似）不受影响
	normal := `{"type":"assistant","message":{"id":"m3","content":[{"type":"text","text":"The model service rejected this request when the key expired. 处理建议：重新签发。"}]}}`
	if evs := parseEngine([]byte(normal)); len(evs) != 1 || evs[0].Kind != "text" {
		t.Fatalf("正常正文被误伤: %+v", evs)
	}
	// 通知后紧跟的 is_error result 仍产出 error 事件
	res := parseEngine([]byte(`{"type":"result","is_error":true,"error_code":500,"errors":["The model service rejected this request. Please check the request and try again."],"usage":{"input_tokens":0,"output_tokens":0}}`))
	if len(res) != 1 || res[0].Kind != "error" {
		t.Fatalf("error result 事件 = %+v", res)
	}
}
