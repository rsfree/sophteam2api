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
