package api

import "testing"

// 测试样本取自线上 /code/v1 MiniMax-M3.1-Flash 的真实泄漏输出
// （plan 模式下模型把特殊 token / 工具调用当正文吐出来）。
func TestStripMiniMaxNoise(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			"前缀噪声 + 正常正文",
			"]<]minimax[>[<tool_call>\n</mm:think>HTTPS 在 HTTP 基础上通过 TLS 加密传输数据并验证服务器身份，而 HTTP 以明文传输数据。",
			"HTTPS 在 HTTP 基础上通过 TLS 加密传输数据并验证服务器身份，而 HTTP 以明文传输数据。",
		},
		{
			"后缀噪声 + 尾部截断残片",
			"TCP三次握手就是客户端和服务器通过发送“连接请求、确认、再次确认”三个报文来确认彼此的收发能力并建立可靠连接的过程。]<]minimax[>[<tool_call>\n]<]minimax[>[</invoke>\n]<]",
			"TCP三次握手就是客户端和服务器通过发送“连接请求、确认、再次确认”三个报文来确认彼此的收发能力并建立可靠连接的过程。",
		},
		{
			"裸 mm:think 标签",
			"</mm:think>直接回答",
			"直接回答",
		},
		{
			"完整 Write 工具调用泄漏（保留参数正文，清掉标记）",
			"]<]minimax[>[<tool_call>\n</mm:think>]<]minimax[>[<tool_call>/invoke name=\"Write\">{\"filePath\":\"/tmp/x/config/plans/p.md\",\"content\":\"# Context\\n\\n计划正文\\n\"}]<]minimax[>[</invoke>\n]<]minimax[>[</tool_call>",
			"{\"filePath\":\"/tmp/x/config/plans/p.md\",\"content\":\"# Context\\n\\n计划正文\\n\"}",
		},
		{
			"name:ExitPlanMode 残片",
			"我会先梳理现有系统边界。不执行改造。]<]minimax[>[<tool_call>\n]<]minimax[>[ name:ExitPlanMode\n{\"reason\":\"需要先读取代码库\"}",
			"我会先梳理现有系统边界。不执行改造。{\"reason\":\"需要先读取代码库\"}",
		},
		{
			"plan / question 缺 '<' 标签残片",
			"]<]minimax[>[<tool_call>plan>\n1. 步骤A\n2. 步骤B\n</plan>]<]minimax[>[<tool_call>question>\n以上回答计划是否覆盖？]<]minimax[>[</question>]<]minimax[>[<tool_call>invoke name=\"my_tool\">]<]minimax[>[</invoke>\n]<]minimax[>[</tool_call>",
			"1. 步骤A\n2. 步骤B\n以上回答计划是否覆盖？",
		},
		{
			"纯噪声清洗后为空",
			"]<]minimax[>[<tool_call>\n]<]minimax[>[</invoke>\n</tool_call>",
			"",
		},
		{
			"正常文本含 <tool_call> 字样不改写",
			"请说明 <tool_call> 标签在 OpenAI 接口中的作用，以及 <tool_call></tool_call> 的配对方式。",
			"请说明 <tool_call> 标签在 OpenAI 接口中的作用，以及 <tool_call></tool_call> 的配对方式。",
		},
		{
			"正常数学/代码文本不改写",
			"当 a < b 时进入分支，等价于 c > d；`if a < b { return }`。",
			"当 a < b 时进入分支，等价于 c > d；`if a < b { return }`。",
		},
		{
			"空字符串",
			"",
			"",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := stripMiniMaxNoise(c.in); got != c.want {
				t.Fatalf("stripMiniMaxNoise() =\n%q\nwant:\n%q", got, c.want)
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
	if out.Content != "正文答案" {
		t.Fatalf("out.Content = %q，期望 %q", out.Content, "正文答案")
	}
}
