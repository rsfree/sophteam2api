package api

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestResolveWorkDirPolicy(t *testing.T) {
	root := t.TempDir()
	inside := filepath.Join(root, "ws")
	if err := os.MkdirAll(inside, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()

	p := &ChatPolicy{WorkRoot: root}

	if got, ok := p.ResolveWorkDir(""); !ok || got != "" {
		t.Fatalf("空头应放行且不指定目录，got=%q ok=%v", got, ok)
	}
	if got, ok := p.ResolveWorkDir(inside); !ok || got == "" {
		t.Fatalf("根内目录应放行，got=%q ok=%v", got, ok)
	}
	if _, ok := p.ResolveWorkDir(outside); ok {
		t.Fatal("根外目录必须拒绝")
	}
	if _, ok := p.ResolveWorkDir(filepath.Join(root, "..")); ok {
		t.Fatal(".. 逃逸必须拒绝")
	}
	if _, ok := p.ResolveWorkDir(filepath.Join(root, "nope")); ok {
		t.Fatal("不存在的目录必须拒绝（EvalSymlinks 会失败）")
	}

	// 未配置 WorkRoot 时，任何工作目录头都不接受：宁可报错也不静默回落到引擎默认目录。
	disabled := &ChatPolicy{}
	if _, ok := disabled.ResolveWorkDir(inside); ok {
		t.Fatal("未配置 WorkRoot 时必须拒绝该头")
	}
}

func TestResolveWorkDirRejectsSymlinkEscape(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	link := filepath.Join(root, "escape")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("当前文件系统不支持符号链接: %v", err)
	}
	p := &ChatPolicy{WorkRoot: root}
	if _, ok := p.ResolveWorkDir(link); ok {
		t.Fatal("指向根外的软链必须拒绝")
	}
}

func TestChatPolicyAllow(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)

	var unlimited ChatPolicy
	for i := 0; i < 100; i++ {
		if !unlimited.allow(now) {
			t.Fatal("RPM=0 应恒放行")
		}
	}

	p := &ChatPolicy{RPM: 2}
	if !p.allow(now) || !p.allow(now) {
		t.Fatal("配额内的前两次应放行")
	}
	if p.allow(now) {
		t.Fatal("超出 RPM 必须拒绝")
	}
	if !p.allow(now.Add(time.Minute)) {
		t.Fatal("下一分钟应重置")
	}

	var nilPolicy *ChatPolicy
	if !nilPolicy.allow(now) {
		t.Fatal("nil 策略应放行")
	}
}

func TestEngineMetaMap(t *testing.T) {
	got := engineMetaMap(engineMeta{Credits: 1.25, NumTurns: 2, DurationMS: 900, Ratio: 0.1})
	for _, k := range []string{"credits", "num_turns", "duration_ms", "context_usage_ratio"} {
		if _, ok := got[k]; !ok {
			t.Fatalf("缺少字段 %s", k)
		}
	}
	if got["credits"] != 1.25 {
		t.Fatalf("credits 应原样透出，got=%v", got["credits"])
	}
}

func TestSafeToolResult(t *testing.T) {
	secret := "Error: open /app/data/pool.json: permission denied"
	if got := safeToolResult(secret, true); got != toolResultErrText {
		t.Fatalf("失败结果必须收敛为固定文案，got=%q", got)
	}
	if strings.Contains(safeToolResult(secret, true), "pool.json") {
		t.Fatal("失败结果不得泄露容器路径")
	}
	ok := safeToolResult("hello", false)
	if ok != "hello" {
		t.Fatalf("成功结果应原样下发，got=%q", ok)
	}
	long := strings.Repeat("あ", toolResultMaxRunes+10)
	if got := safeToolResult(long, false); len([]rune(got)) != toolResultMaxRunes+1 {
		t.Fatalf("超长结果应截断，got runes=%d", len([]rune(got)))
	}
}

func TestCollectCompletionCarriesEngineMeta(t *testing.T) {
	events := make(chan []byte, 4)
	errs := make(chan error, 1)
	events <- []byte(`{"type":"assistant","message":{"content":[{"type":"text","text":"hi"}]}}`)
	events <- []byte(`{"type":"result","subtype":"success","total_credits":0.2685,"duration_ms":776,"num_turns":1,"usage":{"context_usage_ratio":0.1065}}`)
	close(events)
	errs <- nil
	close(errs)

	out, err := collectCompletion(events, errs)
	if err != nil {
		t.Fatalf("聚合失败: %v", err)
	}
	if out.Content != "hi" {
		t.Fatalf("正文应聚合，got=%q", out.Content)
	}
	if out.Engine.Credits != 0.2685 || out.Engine.DurationMS != 776 || out.Engine.NumTurns != 1 {
		t.Fatalf("引擎元数据未透出: %+v", out.Engine)
	}
	if out.Engine.Ratio != 0.1065 {
		t.Fatalf("上下文占比未透出: %v", out.Engine.Ratio)
	}
}

func TestCollectCompletionSanitizesFailedToolResult(t *testing.T) {
	events := make(chan []byte, 4)
	errs := make(chan error, 1)
	// 没有对应 tool_use 的结果会被折叠进正文，这正是错误文案最容易泄漏的路径。
	events <- []byte(`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","is_error":true,"content":[{"type":"text","text":"Error: open /app/data/pool.json: permission denied"}]}]}}`)
	events <- []byte(`{"type":"result","subtype":"success","num_turns":1}`)
	close(events)
	errs <- nil
	close(errs)

	out, err := collectCompletion(events, errs)
	if err != nil {
		t.Fatalf("聚合失败: %v", err)
	}
	if strings.Contains(out.Content, "/app/data") {
		t.Fatalf("失败结果泄漏了容器路径: %q", out.Content)
	}
	if !strings.Contains(out.Content, toolResultErrText) {
		t.Fatalf("失败结果应为固定文案，got=%q", out.Content)
	}
}
