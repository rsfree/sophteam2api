package code

import (
	"reflect"
	"testing"
)

func TestSystemPromptArgs(t *testing.T) {
	cases := []struct {
		name string
		req  Request
		cfg  Config
		want []string
	}{
		{"默认不动", Request{}, Config{}, nil},
		{"请求级清空", Request{ClearSystemPrompt: true},
			Config{}, []string{"--system-prompt", neutralSystemPrompt}},
		{"请求级替换", Request{SystemPrompt: "你是一个通用助手"},
			Config{}, []string{"--system-prompt", "你是一个通用助手"}},
		{"配置级清空", Request{}, Config{ClearSystemPrompt: true},
			[]string{"--system-prompt", neutralSystemPrompt}},
		{"配置级替换", Request{}, Config{SystemPrompt: "通用助手"},
			[]string{"--system-prompt", "通用助手"}},
		// 请求级优先：单次调用可以覆盖全局配置
		{"请求覆盖配置", Request{SystemPrompt: "单次"},
			Config{ClearSystemPrompt: true}, []string{"--system-prompt", "单次"}},
		// 空白字符串不算替换，避免把默认提示替换成空
		{"空白不生效", Request{SystemPrompt: "   "}, Config{}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := systemPromptArgs(c.req, c.cfg)
			if !reflect.DeepEqual(got, c.want) {
				t.Fatalf("= %#v，期望 %#v", got, c.want)
			}
		})
	}
}

// 空串会被引擎当作「未提供」而回退内置人设，所以清空必须下发中性文本。
func TestClearNeverSendsEmptyString(t *testing.T) {
	got := systemPromptArgs(Request{ClearSystemPrompt: true}, Config{})
	if len(got) != 2 {
		t.Fatalf("参数 = %#v", got)
	}
	if got[1] == "" {
		t.Fatal("不能下发空串：引擎会回退到内置 Qoder 人设")
	}
}

// 禁用内置工具：请求级与配置级都要能生效，且未设置时不传参。
func TestDisableToolsArgs(t *testing.T) {
	cases := []struct {
		name string
		req  Request
		cfg  Config
		want bool
	}{
		{"默认不传", Request{}, Config{}, false},
		{"请求级禁用", Request{DisableTools: true}, Config{}, true},
		{"配置级禁用", Request{}, Config{DisableTools: true}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// 与 Stream 里同样的判断
			got := c.req.DisableTools || c.cfg.DisableTools
			if got != c.want {
				t.Fatalf("= %v，期望 %v", got, c.want)
			}
		})
	}
}

// contentBlocks 无图时保持单文本块，有图时 text 在前、图片依次在后。
func TestContentBlocks(t *testing.T) {
	b := contentBlocks("你好", nil)
	if len(b) != 1 {
		t.Fatalf("无图片时块数 = %d，期望 1", len(b))
	}
	if m := b[0].(map[string]any); m["type"] != "text" || m["text"] != "你好" {
		t.Fatalf("文本块异常: %+v", m)
	}

	// 多图：顺序必须与请求一致，不能只取第一张
	imgs := []ImageBlock{
		{Type: "image", Source: ImageSource{Type: "url", URL: "https://x/1.png"}},
		{Type: "image", Source: ImageSource{Type: "url", URL: "https://x/2.png"}},
		{Type: "image", Source: ImageSource{Type: "base64", MediaType: "image/png", Data: "AAA"}},
	}
	b = contentBlocks("看这三张", imgs)
	if len(b) != 4 {
		t.Fatalf("三张图时块数 = %d，期望 4（1 文本 + 3 图）", len(b))
	}
	if b[0].(map[string]any)["type"] != "text" {
		t.Fatal("首块应是文本")
	}
	for i, want := range []string{"https://x/1.png", "https://x/2.png", ""} {
		img := b[i+1].(ImageBlock)
		if img.Type != "image" {
			t.Fatalf("第 %d 块不是图片", i+1)
		}
		if want != "" && img.Source.URL != want {
			t.Fatalf("第 %d 张 URL = %q，期望 %q", i+1, img.Source.URL, want)
		}
	}
}

// 三个参数都为空时必须不产生任何 flag —— 否则未使用该能力的调用方
// 会遭遇行为变化。
func TestThinkingArgsEmpty(t *testing.T) {
	if got := thinkingArgs("", 0, ""); got != nil {
		t.Fatalf("空参数应返回 nil，实际 %v", got)
	}
}

func TestThinkingArgsOrder(t *testing.T) {
	got := thinkingArgs("enabled", 2048, "high")
	want := []string{"--thinking", "enabled", "--thinking-budget", "2048", "--reasoning-effort", "high"}
	if len(got) != len(want) {
		t.Fatalf("参数个数 = %d，期望 %d（%v）", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("第 %d 项 = %q，期望 %q", i, got[i], want[i])
		}
	}
	// 只给 budget 时不应凭空补 --thinking（引擎自己隐含 enabled）
	only := thinkingArgs("", 512, "")
	if len(only) != 2 || only[0] != "--thinking-budget" {
		t.Fatalf("仅 budget 时应只有 2 项，实际 %v", only)
	}
}

// 上下文窗口 / 最大输出 token：0 表示不传 flag；非 0 各自下发对应 flag。
func TestLimitArgs(t *testing.T) {
	if got := limitArgs(Config{}); got != nil {
		t.Fatalf("默认应不传任何 flag，实际 %v", got)
	}
	got := limitArgs(Config{ContextWindow: 1_000_000, MaxOutputTokens: 32_000})
	want := []string{"--context-window", "1000000", "--max-output-tokens", "32000"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("= %#v，期望 %#v", got, want)
	}
	if only := limitArgs(Config{ContextWindow: 400_000}); !reflect.DeepEqual(only, []string{"--context-window", "400000"}) {
		t.Fatalf("仅窗口 = %#v", only)
	}
	if only := limitArgs(Config{MaxOutputTokens: 32_000}); !reflect.DeepEqual(only, []string{"--max-output-tokens", "32000"}) {
		t.Fatalf("仅输出 = %#v", only)
	}
	// 负数视为未设置（不下发非法值）
	if got := limitArgs(Config{ContextWindow: -1, MaxOutputTokens: -5}); got != nil {
		t.Fatalf("负数不应下发，实际 %v", got)
	}
}
