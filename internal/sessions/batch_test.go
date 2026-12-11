package sessions

import (
	"path/filepath"
	"testing"
)

// 批量导入必须逐条返回结果：一行坏掉不能拖垮其余行。
func TestImportBatchPartialFailure(t *testing.T) {
	st := New(filepath.Join(t.TempDir(), "sessions.json"))
	text := `
{"token":"tok-alpha","refreshToken":"r1"}
{}                                      
{"token":"tok-beta"}
# 这一行是注释，跳过
`
	res := st.ImportBatch(text, "batch")
	if len(res) != 3 {
		t.Fatalf("结果条数 = %d，期望 3（注释与空行跳过）", len(res))
	}
	if !res[0].OK || !res[0].Created {
		t.Fatalf("第 1 行应新建成功: %+v", res[0])
	}
	if res[1].OK || res[1].Error == "" {
		t.Fatalf("第 2 行（缺 token）应失败并带原因: %+v", res[1])
	}
	if !res[2].OK {
		t.Fatalf("第 3 行应成功: %+v", res[2])
	}
	// 行号必须指向原文行，便于用户定位
	if res[1].Line != 3 {
		t.Fatalf("失败行号 = %d，期望 3", res[1].Line)
	}
}

// 重复导入同一凭据必须幂等：不新建、不改指纹。
func TestImportBatchIdempotent(t *testing.T) {
	st := New(filepath.Join(t.TempDir(), "sessions.json"))
	line := `{"token":"tok-same","refreshToken":"r1"}`

	first := st.ImportBatch(line, "")
	if !first[0].Created {
		t.Fatal("首次导入应新建")
	}
	second := st.ImportBatch(line, "")
	if second[0].Created {
		t.Fatal("重复导入不应新建")
	}
	if !second[0].OK || second[0].ID != first[0].ID {
		t.Fatalf("重复导入应命中同一条: %+v vs %+v", second[0], first[0])
	}
	if got := len(st.snapshotLocked()); got != 1 {
		t.Fatalf("会话数 = %d，期望 1", got)
	}
}

// 空文本没有任何可导项，不应报错也不应产生条目。
func TestImportBatchEmpty(t *testing.T) {
	st := New(filepath.Join(t.TempDir(), "sessions.json"))
	if res := st.ImportBatch("\n  \n#only comment\n", ""); len(res) != 0 {
		t.Fatalf("空输入结果 = %+v", res)
	}
	if got := len(st.snapshotLocked()); got != 0 {
		t.Fatalf("会话数 = %d", got)
	}
}
