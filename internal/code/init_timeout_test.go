package code

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type offlineSAT struct{}

func (offlineSAT) LoggedIn() bool                                     { return true }
func (offlineSAT) SAT(context.Context) (string, error)                { return "", nil }
func (offlineSAT) SATExpiring(context.Context) (string, int64, error) { return "", 0, nil }

// 子进程读取 initialize 后保持沉默，验证两个异步入口返回后保护仍然有效。
func TestAsyncInitializeTimeout(t *testing.T) {
	if testing.Short() {
		t.Skip("需要等待真实的 25 秒初始化超时")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "silent-engine")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nwhile read -r line; do :; done\n"), 0700); err != nil {
		t.Fatal(err)
	}
	timeout := make(chan struct{}, 2)
	r := New(Config{EnginePath: path, DefaultWorkDir: dir, SAT: offlineSAT{}, Timeout: 35 * time.Second, Logf: func(_ string, _ ...any) { timeout <- struct{}{} }})
	ctx, cancel := context.WithTimeout(context.Background(), 32*time.Second)
	defer cancel()
	start := time.Now()
	_, errs, err := r.Stream(ctx, Request{Prompt: "test"})
	if err != nil {
		t.Fatal(err)
	}
	sess, err := r.RunSession(ctx, Request{Prompt: "test"})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	for _, ch := range []<-chan error{errs, sess.Errs} {
		select {
		case err := <-ch:
			if err == nil || time.Since(start) < 25*time.Second || ctx.Err() != nil {
				t.Fatalf("初始化保护未生效 %v, %v", time.Since(start), err)
			}
		case <-ctx.Done():
			t.Fatal("未触发初始化超时")
		}
	}
	if len(timeout) != 2 {
		t.Fatalf("超时触发 %d 次", len(timeout))
	}
}
