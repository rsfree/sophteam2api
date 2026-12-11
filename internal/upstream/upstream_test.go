package upstream

import "testing"

func TestNormalize(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", Default},
		{"https://api.sophnet.com", "https://api.sophnet.com"},
		{"https://api.sophnet.com/", "https://api.sophnet.com"},
		{"https://api.sophnet.com/v1", "https://api.sophnet.com"},
		{"https://api.sophnet.com/v1/", "https://api.sophnet.com"},
		{"https://api.sophnet.com/v1/chat/completions", "https://api.sophnet.com"},
		{"https://www.sophnet.com/api/open-apis", Default},
		{"https://www.sophnet.com/api/open-apis/v1", Default},
		{"https://www.sophnet.com/api/open-apis/v1/messages", Default},
		{"https://www.sophnet.com/api/open-apis/anthropic", Default},
		{" api.sophnet.com/v1/responses ", "https://api.sophnet.com"},
		{"https://api.sophnet.com/v1/models", "https://api.sophnet.com"},
	}
	for _, c := range cases {
		if got := Normalize(c.in); got != c.want {
			t.Errorf("Normalize(%q) = %q，期望 %q", c.in, got, c.want)
		}
	}
}

func TestSame(t *testing.T) {
	if !Same("https://www.sophnet.com/api/open-apis/v1/chat/completions", Default) {
		t.Fatal("同一入口的不同写法应判定相等")
	}
	if Same(APIDomain, Default) {
		t.Fatal("api.sophnet.com 与 www 前缀是两个门牌，不应相等")
	}
}
