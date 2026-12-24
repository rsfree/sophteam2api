package clientkeys

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAddVerifyAndPersist(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "keys.json")
	st := New(path)
	if err := st.Load(); err != nil {
		t.Fatalf("Load 空表: %v", err)
	}

	plain, key, err := st.Add("A", "测试")
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	if plain == "" || len(key.Tail) != 4 || key.Hash == "" {
		t.Fatalf("Add 返回不对: %q %+v", plain, key)
	}
	if !st.Verify(plain) {
		t.Fatal("新建密钥应通过校验")
	}
	if st.Verify("sk-wrong") || st.Verify("") {
		t.Fatal("错误/空密钥不应通过")
	}

	// 重新加载后仍可用，且计数已落盘
	_ = st.Save()
	st2 := New(path)
	if err := st2.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !st2.Verify(plain) {
		t.Fatal("重载后密钥应仍可用")
	}

	off := false
	if _, ok := st2.Update(key.ID, nil, nil, &off); !ok {
		t.Fatal("Update 未找到")
	}
	if st2.Verify(plain) {
		t.Fatal("禁用后不应通过")
	}
	if !st2.Remove(key.ID) {
		t.Fatal("Remove 失败")
	}
	if st2.Verify(plain) {
		t.Fatal("删除后不应通过")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("状态文件应存在: %v", err)
	}
}

func TestStoreWithoutPath(t *testing.T) {
	st := New("")
	plain, _, err := st.Add("m", "")
	if err != nil || !st.Verify(plain) {
		t.Fatalf("内存模式应可用: %v", err)
	}
	if err := st.Save(); err != nil {
		t.Fatalf("空路径 Save 应无错: %v", err)
	}
}
