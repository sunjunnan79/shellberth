package gateway

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"shellberth/gateway/internal/execd"
)

// 网关不从 HTTP 200 直接推断进程已退出，必须检查当前租约的独立回执。
func TestExecutionReceipt(t *testing.T) {
	dir := t.TempDir()
	if admit(dir, 30) == nil {
		t.Fatal("无监督确认不能执行业务代码")
	}
	write := func(name, value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("ready", "1")
	if err := admit(dir, 3); err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"abandoned", "failed", "", "unknown"} {
		write("result", value)
		if receipt(dir) == nil {
			t.Fatal("错误接受结果", value)
		}
	}
	write("result", "timeout")
	if !errors.Is(receipt(dir), execd.ErrTimeout) {
		t.Fatal("超时分类错误")
	}
	write("result", "oom")
	var f fault
	if !errors.As(receipt(dir), &f) || f.code != "memory_exceeded" {
		t.Fatal("内存分类错误")
	}
	write("result", "ok")
	if err := receipt(dir); err != nil {
		t.Fatal(err)
	}
}
