package main

import (
	"os"
	"syscall"
	"testing"
)

func TestLeaseName(t *testing.T) {
	// 无挂载的能力探测照常执行，工作区来源必须精确匹配服务端生成的租约。
	args := []string{"--bind", shared + "lease-123/plain", "/workspace"}
	if name, _, err := parseLease(args); err != nil || name != "lease-123" {
		t.Fatal(name, err)
	}
	if name, _, err := parseLease([]string{"--version"}); err != nil || name != "" {
		t.Fatal(name, err)
	}
	if _, _, err := parseLease(append(args, args...)); err == nil {
		t.Fatal("重复绑定应被拒绝")
	}
	args[1] = shared + "lease-123/../plain"
	if _, _, err := parseLease(args); err == nil {
		t.Fatal("不规范路径应被拒绝")
	}
}

func TestOwnerExit(t *testing.T) {
	// 本测试只打开两个独立的目录描述符，不需要 cgroup 写权限。
	path := t.TempDir()
	owner, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	observer, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer observer.Close()
	if err := syscall.Flock(int(owner.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if !held(observer) {
		t.Fatal("未识别存活租约")
	}
	owner.Close()
	if held(observer) {
		t.Fatal("网关退出后必须撤销租约")
	}
}

func TestPropagatedView(t *testing.T) {
	args := []string{"--bind", "/views/lease-42", "/workspace"}
	if name, view, err := parseLease(args); err != nil || !view || name != "lease-42" {
		t.Fatal(name, err)
	}
	args[1] = "/views/lease-42/../lease-7"
	if _, _, err := parseLease(args); err == nil {
		t.Fatal("禁止非标准视图路径")
	}
	if verifyMount(t.TempDir(), uint32(os.Getuid())) == nil {
		t.Fatal("禁止普通目录冒充工作区")
	}
}
