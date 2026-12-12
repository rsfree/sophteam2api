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
