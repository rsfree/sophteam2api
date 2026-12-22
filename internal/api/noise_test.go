package api

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/rsfree/sophteam2api/internal/reqlog"
)

// 测试样本取自线上 /code/v1 MiniMax-M3.1-Flash / M4 的真实泄漏输出
// （plan 模式下模型把特殊 token / 工具调用当正文吐出来）。
func TestSanitizeMiniMaxText(t *testing.T) {
	cases := []struct {
		name         string
		in           string
		want         string
		wantUnusable bool
	}{
		{
			"前缀噪声 + 正常正文",
			"]<]minimax[>[<tool_call>\n</mm:think>HTTPS 在 HTTP 基础上通过 TLS 加密传输数据并验证服务器身份，而 HTTP 以明文传输数据。",
			"HTTPS 在 HTTP 基础上通过 TLS 加密传输数据并验证服务器身份，而 HTTP 以明文传输数据。", false,
		},
		{
			"后缀噪声 + 尾部截断残片",
			"TCP三次握手就是客户端和服务器通过发送“连接请求、确认、再次确认”三个报文来确认彼此的收发能力并建立可靠连接的过程。]<]minimax[>[<tool_call>\n]<]minimax[>[</invoke>\n]<]",
			"TCP三次握手就是客户端和服务器通过发送“连接请求、确认、再次确认”三个报文来确认彼此的收发能力并建立可靠连接的过程。", false,
		},
		{
			"裸 mm:think 标签",
			"</mm:think>直接回答",
			"直接回答", false,
		},
		{
			"Write 工具调用的 JSON 抽取 content 作为正文",
			"]<]minimax[>[<tool_call>\n</mm:think>]<]minimax[>[<tool_call>/invoke name=\"Write\">{\"filePath\":\"/tmp/x/config/plans/p.md\",\"content\":\"# Context\\n\\n计划正文\\n\"}]<]minimax[>[</invoke>\n]<]minimax[>[</tool_call>",
			"# Context\n\n计划正文", false,
		},
		{
			"name:ExitPlanMode 残片只保留前文、内部理由不外泄",
			"我会先梳理现有系统边界。不执行改造。]<]minimax[>[<tool_call>\n]<]minimax[>[ name:ExitPlanMode\n{\"reason\":\"需要先读取代码库\"}",
			"我会先梳理现有系统边界。不执行改造。", false,
		},
		{
			"plan / question 缺 '<' 标签残片",
			"]<]minimax[>[<tool_call>plan>\n1. 步骤A\n2. 步骤B\n</plan>]<]minimax[>[<tool_call>question>\n以上回答计划是否覆盖？]<]minimax[>[</question>]<]minimax[>[<tool_call>invoke name=\"my_tool\">]<]minimax[>[</invoke>\n]<]minimax[>[</tool_call>",
			"1. 步骤A\n2. 步骤B\n以上回答计划是否覆盖？", false,
		},
		{
			"纯噪声清洗后为空且行为不可用",
			"]<]minimax[>[<tool_call>\n]<]minimax[>[</invoke>\n</tool_call>",
			"", true,
		},
		{
			"Bash 工具载荷整段丢弃、保留前文",
			"我会先以只读方式梳理目录结构，再给出重构步骤。]<]minimax[>[<tool_call>\n]<]minimax[>[<invoke name=\"functions.Bash\">\n{\"command\":\"pwd && find . -type f\",\"workdir\":\".\"}\n]<]minimax[>[</input>]<]minimax[>[</invoke>\n]<]minimax[>[</tool_call>",
			"我会先以只读方式梳理目录结构，再给出重构步骤。", false,
		},
		{
			"Bash JSON 载荷整段丢弃后不可用",
			"]<]minimax[>[<tool_call>\n{\"name\":\"Bash\",\"arguments\":{\"command\":\"pwd\"}}\n</tool_call>",
			"", true,
		},
		{
			"container.exec 载荷整段丢弃",
			"]<]minimax[>[<tool_call>\n]<]minimax[>[<container.exec>\n{\"cmd\":\"pwd\",\"workdir\":\"/tmp\"}\n</container.exec>\n</tool_call>",
			"", true,
		},
		{
			"畸形 tool_call 属性残片",
			"]<]minimax[>[<tool_call>file_operations_0fdf40\">]<]minimax[>[<parameter name=\"command\">true]<]minimax[>[</parameter>]<]minimax[>[</invoke>\n]<]minimax[>[</tool_call>",
			"", true,
		},
		{
			"畸形 AskUserQuestion JSON 载荷不可用",
			"]<]minimax[>[<tool_call>\n]<]minimax[>[<tool_call> name\":\"AskUserQuestion\">\n  \"questions\": [\n    {\"header\": \"改造目标\", \"question\": \"优先解决什么问题？\", \"options\": []}\n  ]\n}",
			"", true,
		},
		{
			"to=functions.Write 前文 + content 抽取 + 尾部垃圾丢弃",
			"我会将任务拆分为可回滚、可验证的执行步骤。]<]minimax[>[<tool_call>\n]<]minimax[>[ TODO to=functions.Write code (commentary  જશે?)  񟿿\n{\"file_path\":\"/tmp/sophteam-code-1/config/plans/p.md\",\"content\":\"# 计划\\n\\n步骤一\"}\n]<]minimax[>[<tool_call> of commentary  codeWinvalid recipient? Let's try.",
			"我会将任务拆分为可回滚、可验证的执行步骤。\n\n# 计划\n\n步骤一", false,
		},
		{
			"invoke Write JSON（content + path）抽取正文",
			"]<]minimax[>[<tool_call>\n]<]minimax[>[<invoke name=\"Write\">{\"content\":\"# 三个月 Kubernetes 学习计划\\n\\n## Context\\n\\n正文\",\"path\":\"/tmp/x/plans/p.md\"}]<]minimax[>[</content>]<]minimax[>[</invoke>\n]<]minimax[>[</tool_call>",
			"# 三个月 Kubernetes 学习计划\n\n## Context\n\n正文", false,
		},
		{
			"step/tool_name/parameters/path 元数据剔除后保留计划正文",
			"]<]minimax[>[<tool_call>\n]<]minimax[>[<step>\n  <tool_name>Write</tool_name>\n  <parameters>\n    <path>/tmp/sophteam-code-1/config/plans/x.md</path>\n    # Rust 学习路线图\n\n## Context\n    先学所有权。\n  </parameters>\n</step>]<]minimax[>[</tool_call>",
			"# Rust 学习路线图\n\n## Context\n    先学所有权。", false,
		},
		{
			"to=functions.list_mcp_resources + 英文思维链泄漏不可用",
			"]<]minimax[>[<tool_call>\n]<]minimax[>[<to=functions.list_mcp_resources  code\n{}\nThe user wants a task execution plan. I need to inspect the repository.",
			"", true,
		},
		{
			"Markdown 正文前带标记保留正文",
			"]<]minimax[>[<tool_call> Redis 缓存雪崩应对方案实施计划\n\n我先检查仓库中缓存、Redis 初始化、TTL、热点 Key 及降级相关实现。",
			"Redis 缓存雪崩应对方案实施计划\n\n我先检查仓库中缓存、Redis 初始化、TTL、热点 Key 及降级相关实现。", false,
		},
		{
			"畸形 invoke 残片不可用",
			"]<]minimax[>[<tool_call>\n]<]minimax[>[<invoke_Researcher_arduino-explorer\">void main(){/*TBD*/}\n</tool_call>",
			"", true,
		},
		{
			"参数元素 content 保留内文",
			"]<]minimax[>[<tool_call>\n<invoke name=\"Write\">\n<parameter name=\"path\">/tmp/x.md</parameter>\n<parameter name=\"content\"># 参数里的正文</parameter>\n</invoke>\n</tool_call>",
			"# 参数里的正文", false,
		},
		{
			"正常文本含 <tool_call> 字样不改写",
			"请说明 <tool_call> 标签在 OpenAI 接口中的作用，以及 <tool_call></tool_call> 的配对方式。",
			"请说明 <tool_call> 标签在 OpenAI 接口中的作用，以及 <tool_call></tool_call> 的配对方式。", false,
		},
		{
			"正常数学/代码文本不改写",
			"当 a < b 时进入分支，等价于 c > d；`if a < b { return }`。",
			"当 a < b 时进入分支，等价于 c > d；`if a < b { return }`。", false,
		},
		{
			"正常 JSON 答案不改写",
			`{"name":"sophteam","path":"/v1/models","content":"ok"}`,
			`{"name":"sophteam","path":"/v1/models","content":"ok"}`, false,
		},
		{
			"空字符串",
			"", "", false,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res := sanitizeMiniMaxText(c.in)
			if res.Text != c.want || res.Unusable != c.wantUnusable {
				t.Fatalf("sanitizeMiniMaxText() = {Text:%q Unusable:%v}，期望 {Text:%q Unusable:%v}",
					res.Text, res.Unusable, c.want, c.wantUnusable)
			}
		})
	}
}

// 接入点验证：非流式聚合（collectCompletion）同样经过清洗，输出正文不含标记。
func TestCollectCompletionStripsNoise(t *testing.T) {
	events := make(chan []byte, 2)
	errs := make(chan error, 1)
	events <- []byte(`{"type":"assistant","message":{"id":"m1","content":[{"type":"text","text":"]<]minimax[>[<tool_call>\n</mm:think>正文答案"}]}}`)
	events <- []byte(`{"type":"result","usage":{"input_tokens":10,"output_tokens":5}}`)
	close(events)
	errs <- nil
	out, err := collectCompletion(events, errs)
	if err != nil {
		t.Fatalf("collectCompletion err = %v", err)
	}
	if out.Content != "正文答案" || out.NoiseUnusable {
		t.Fatalf("out.Content = %q NoiseUnusable=%v，期望 %q", out.Content, out.NoiseUnusable, "正文答案")
	}
}

// 非流式：整段工具调用泄漏不返回空正文，而是标记 NoiseUnusable 并保留用量。
func TestCollectCompletionNoiseOnlyUnusable(t *testing.T) {
	events := make(chan []byte, 2)
	errs := make(chan error, 1)
	events <- []byte(`{"type":"assistant","message":{"id":"m1","content":[{"type":"text","text":"]<]minimax[>[<tool_call>\n{\"name\":\"Bash\",\"arguments\":{\"command\":\"pwd\"}}\n</tool_call>"}]}}`)
	events <- []byte(`{"type":"result","usage":{"input_tokens":10,"output_tokens":5},"total_credits":0.5}`)
	close(events)
	errs <- nil
	out, err := collectCompletion(events, errs)
	if err != nil {
		t.Fatalf("collectCompletion err = %v", err)
	}
	if !out.NoiseUnusable || out.Content != "" {
		t.Fatalf("NoiseUnusable=%v Content=%q，期望整段不可用", out.NoiseUnusable, out.Content)
	}
	if out.Engine.InputTokens != 10 || out.Engine.OutputTokens != 5 || out.Engine.Credits != 0.5 {
		t.Fatalf("用量未保留: %+v", out.Engine)
	}
}

// 非流式：Write 泄漏从 JSON 抽出 content 作为正文。
func TestCollectCompletionExtractsWriteContent(t *testing.T) {
	events := make(chan []byte, 2)
	errs := make(chan error, 1)
	events <- []byte(`{"type":"assistant","message":{"id":"m1","content":[{"type":"text","text":"]<]minimax[>[<tool_call>\n{\"file_path\":\"/tmp/p.md\",\"content\":\"# 计划正文\"}\n</tool_call>"}]}}`)
	events <- []byte(`{"type":"result","usage":{"input_tokens":10,"output_tokens":5}}`)
	close(events)
	errs <- nil
	out, err := collectCompletion(events, errs)
	if err != nil {
		t.Fatalf("collectCompletion err = %v", err)
	}
	if out.NoiseUnusable || out.Content != "# 计划正文" {
		t.Fatalf("Content=%q NoiseUnusable=%v", out.Content, out.NoiseUnusable)
	}
}

// noiseChatScript 把若干行引擎事件拼成 offlineChat 的假引擎输出（单引号内不允许出现单引号）。
func noiseChatScript(lines ...string) string {
	var b strings.Builder
	for _, line := range lines {
		if strings.ContainsRune(line, '\'') {
			panic("测试事件里不要放单引号: " + line)
		}
		fmt.Fprintf(&b, "printf '%%s\\n' '%s'\n", line)
	}
	return b.String()
}

// 非流式 HTTP：整段泄漏返回 502 invalid_upstream_response，用量照常记入请求日志。
func TestChatNoiseOnlyReturnsUpstreamError(t *testing.T) {
	body := noiseChatScript(
		`{"type":"assistant","message":{"id":"m1","content":[{"type":"text","text":"]<]minimax[>[<tool_call>\n{\"name\":\"Bash\",\"arguments\":{\"command\":\"pwd\"}}\n</tool_call>"}]}}`,
		`{"type":"result","usage":{"input_tokens":10,"output_tokens":5},"total_credits":0.5}`,
	)
	s := offlineChat(t, body)
	w := postChat(s, plainChat, s.AdminKey, "")
	checkChatError(t, w, http.StatusBadGateway, "invalid_upstream_response")
	rec := s.ReqLog.Recent(1, reqlog.Filter{})[0]
	if rec.Status != http.StatusBadGateway || rec.PromptTokens != 10 || rec.OutputTokens != 5 || rec.Credits != 0.5 {
		t.Fatalf("请求日志异常: %+v", rec)
	}
}

// 流式 HTTP：整段泄漏发送流内错误帧与 [DONE]，不伪造 finish=stop。
func TestChatStreamNoiseOnlyReturnsErrorFrame(t *testing.T) {
	body := noiseChatScript(
		`{"type":"assistant","message":{"id":"m1","content":[{"type":"text","text":"]<]minimax[>[<tool_call>\n{\"name\":\"Bash\",\"arguments\":{\"command\":\"pwd\"}}\n</tool_call>"}]}}`,
		`{"type":"result","usage":{"input_tokens":10,"output_tokens":5},"total_credits":0.5}`,
	)
	s := offlineChat(t, body)
	w := postChat(s, `{"stream":true,"messages":[{"role":"user","content":"chat"}]}`, s.AdminKey, "")
	if w.Code != http.StatusOK {
		t.Fatalf("SSE 应已写出 200，得到 %d %s", w.Code, w.Body.String())
	}
	out := w.Body.String()
	if !strings.Contains(out, `"stream_interrupted"`) || !strings.Contains(out, "data: [DONE]") {
		t.Fatalf("缺少流内错误帧或 [DONE]: %s", out)
	}
	if strings.Contains(out, `"finish_reason":"stop"`) {
		t.Fatalf("整段泄漏不应伪造 stop: %s", out)
	}
	rec := s.ReqLog.Recent(1, reqlog.Filter{})[0]
	if rec.Status != http.StatusBadGateway || rec.Error != "stream_interrupted" || rec.Credits != 0.5 {
		t.Fatalf("请求日志异常: %+v", rec)
	}
}

// 非流式 HTTP：Write 泄漏抽出 content 正常返回 200。
func TestChatNoiseWriteContentReturns200(t *testing.T) {
	body := noiseChatScript(
		`{"type":"assistant","message":{"id":"m1","content":[{"type":"text","text":"]<]minimax[>[<tool_call>\n{\"file_path\":\"/tmp/p.md\",\"content\":\"# 计划正文\"}\n</tool_call>"}]}}`,
		`{"type":"result","usage":{"input_tokens":10,"output_tokens":5}}`,
	)
	s := offlineChat(t, body)
	w := postChat(s, plainChat, s.AdminKey, "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"content":"# 计划正文"`) {
		t.Fatalf("响应异常 %d %s", w.Code, w.Body.String())
	}
}

// 流式：引擎上游拒绝（assistant 通知文本 + is_error result）不应把错误文案当正文下发，
// 也不应凭空生成估算 usage；非流式仍返回 502。
func TestChatEngineRejectionNoticeNotContent(t *testing.T) {
	body := noiseChatScript(
		`{"type":"assistant","message":{"id":"m1","content":[{"type":"text","text":"The model service rejected this request. Please check the request and try again."}]}}`,
		`{"type":"result","is_error":true,"error_code":500,"errors":["The model service rejected this request. Please check the request and try again."],"usage":{"input_tokens":0,"output_tokens":0}}`,
	)
	s := offlineChat(t, body)
	w := postChat(s, `{"stream":true,"thinking":"disabled","messages":[{"role":"user","content":"hi"}]}`, s.AdminKey, "")
	out := w.Body.String()
	if strings.Contains(out, "The model service rejected") {
		t.Fatalf("错误通知泄漏进正文: %s", out)
	}
	if !strings.Contains(out, `"stream_interrupted"`) || !strings.Contains(out, "data: [DONE]") {
		t.Fatalf("缺少流内错误帧或 [DONE]: %s", out)
	}
	if strings.Contains(out, `"content"`) {
		t.Fatalf("不应有正文帧: %s", out)
	}
	if strings.Contains(out, `"usage"`) {
		t.Fatalf("引擎真实用量为 0 时不应下发估算 usage 帧: %s", out)
	}
	w2 := postChat(s, `{"thinking":"disabled","messages":[{"role":"user","content":"hi"}]}`, s.AdminKey, "")
	checkChatError(t, w2, http.StatusBadGateway, "invalid_upstream_response")
}
