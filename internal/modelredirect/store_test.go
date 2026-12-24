package modelredirect

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReplacePersistsAndReloads(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sub", "redirects.json")
	s := New(path)
	if err := s.Load(); err != nil { // 文件不存在视为空表
		t.Fatalf("missing file Load: %v", err)
	}
	rules := []Rule{
		{From: "deepseek-flash", To: "DeepSeek-V4.1-Flash-1214"},
		{From: "glm-5-4", To: "GLM-5.4"},
	}
	got, err := s.Replace(rules)
	if err != nil {
		t.Fatalf("Replace: %v", err)
	}
	if len(got) != 2 || got[0] != rules[0] || got[1] != rules[1] {
		t.Fatalf("Replace 返回值异常: %+v", got)
	}
	if s.Len() != 2 {
		t.Fatalf("Len = %d", s.Len())
	}
	if to, ok := s.Lookup("glm-5-4"); !ok || to != "GLM-5.4" {
		t.Fatalf("Lookup = %q, %v", to, ok)
	}
	if _, ok := s.Lookup("unknown"); ok {
		t.Fatal("未知名字不应命中")
	}

	// 落盘内容可被新实例原样读回，顺序保持。
	s2 := New(path)
	if err := s2.Load(); err != nil {
		t.Fatalf("reload: %v", err)
	}
	if list := s2.List(); len(list) != 2 || list[0] != rules[0] || list[1] != rules[1] {
		t.Fatalf("reload = %+v", list)
	}
	buf, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc fileDoc
	if err := json.Unmarshal(buf, &doc); err != nil || doc.Version != 1 || len(doc.Redirects) != 2 {
		t.Fatalf("文件内容异常: %s (%v)", buf, err)
	}
}

func TestReplaceTrimsAndIgnoresBlankRows(t *testing.T) {
	s := New("")
	got, err := s.Replace([]Rule{
		{From: "  ", To: ""}, // 整行空白：忽略
		{From: " glm-5-4 ", To: " GLM-5.4 "},
	})
	if err != nil {
		t.Fatalf("Replace: %v", err)
	}
	if len(got) != 1 || got[0].From != "glm-5-4" || got[0].To != "GLM-5.4" {
		t.Fatalf("got = %+v", got)
	}
}

func TestReplaceValidationKeepsOldRules(t *testing.T) {
	s := New("")
	if _, err := s.Replace([]Rule{{From: "a", To: "A"}}); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name  string
		rules []Rule
		want  string
	}{
		{"缺右边", []Rule{{From: "a", To: ""}}, "都必须填写"},
		{"缺左边", []Rule{{From: "", To: "A"}}, "都必须填写"},
		{"左右相同", []Rule{{From: "a", To: "a"}}, "无需重定向"},
		{"左边重复", []Rule{{From: "a", To: "A"}, {From: "a", To: "B"}}, "重复"},
		{"空白字符", []Rule{{From: "a b", To: "A"}}, "空白字符"},
		{"名字过长", []Rule{{From: strings.Repeat("x", maxNameLen+1), To: "A"}}, "超过"},
		{"链式", []Rule{{From: "a", To: "b"}, {From: "b", To: "C"}}, "也是重定向名"},
		{"环状", []Rule{{From: "a", To: "b"}, {From: "b", To: "a"}}, "直接填最终上游 id"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := s.Replace(c.rules); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v，期望包含 %q", err, c.want)
			}
			// 校验失败不能改动现有规则
			if s.Len() != 1 || s.List()[0].From != "a" || s.List()[0].To != "A" {
				t.Fatalf("失败后规则被改动: %+v", s.List())
			}
		})
	}
	many := make([]Rule, MaxRules+1)
	for i := range many {
		many[i] = Rule{From: fmt.Sprintf("m%d", i), To: fmt.Sprintf("T%d", i)}
	}
	if _, err := s.Replace(many); err == nil || !strings.Contains(err.Error(), "最多") {
		t.Fatalf("超过上限应拒绝: %v", err)
	}
}

func TestLoadRejectsCorruptFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "redirects.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := New(path).Load(); err == nil {
		t.Fatal("坏 JSON 应报错")
	}
	// 合法 JSON 但规则无效（左边重复）
	if err := os.WriteFile(path, []byte(`{"version":1,"redirects":[{"from":"a","to":"A"},{"from":"a","to":"B"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := New(path).Load(); err == nil || !strings.Contains(err.Error(), "无效") {
		t.Fatalf("无效规则应报错: %v", err)
	}
}

func TestNilStoreIsSafe(t *testing.T) {
	var s *Store
	if to, ok := s.Lookup("x"); ok || to != "" {
		t.Fatalf("nil Lookup = %q, %v", to, ok)
	}
	if s.List() != nil || s.Len() != 0 {
		t.Fatalf("nil List/Len 异常: %v %d", s.List(), s.Len())
	}
}
