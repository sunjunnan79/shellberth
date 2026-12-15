package main

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const root = "/run/jobs"

// 每个隔离会话只有一次业务调用。上限覆盖 bwrap、会话 Shell 及其所有后代。
var limits = map[string]string{
	"memory.max": "536870912", "memory.swap.max": "0", "memory.oom.group": "1",
	"cpu.max": "50000 100000", "pids.max": "64",
}

func read(path string) (string, error) {
	data, err := os.ReadFile(path)
	return strings.TrimSpace(string(data)), err
}

func set(path, value string) error {
	if err := os.WriteFile(path, []byte(value), 0600); err != nil {
		return err
	}
	if got, err := read(path); err != nil || got != value {
		return fmt.Errorf("资源配置未生效 %s", path)
	}
	return nil
}

// 只接受容器自己的 cgroup 命名空间。不要绑定宿主机的 cgroup 根目录。
// 先验证外层总预算和成员，避免误操作其他工作负载。初始化期间尚未启动 Execd。
func setup() error {
	if v, err := read("/proc/self/cgroup"); err != nil || v != "0::/" {
		return errors.New("需要私有 cgroup v2 命名空间")
	}
	if err := os.Mkdir(root, 0700); err != nil {
		return err
	}
	if err := syscall.Mount("none", root, "cgroup2", syscall.MS_NODEV|syscall.MS_NOSUID|syscall.MS_NOEXEC, ""); err != nil {
		return fmt.Errorf("挂载私有 cgroup: %w", err)
	}
	for _, key := range []string{"memory.max", "cpu.max", "pids.max"} {
		v, err := read(root + "/" + key)
		if err != nil || v == "" || strings.HasPrefix(v, "max") {
			return fmt.Errorf("缺少容器总限额 %s", key)
		}
	}
	if swap, err := read(root + "/memory.swap.max"); err != nil || swap != "0" {
		return errors.New("执行器必须关闭 swap")
	}
	members, err := read(root + "/cgroup.procs")
	if err != nil {
		return err
	}
	for _, pid := range strings.Fields(members) {
		if pid != "1" && pid != strconv.Itoa(os.Getpid()) {
			return errors.New("执行器初始化时存在未知进程")
		}
	}
	// 先把 docker-init 与监督进程移到叶节点，空父节点才可启用子树控制器。
	if err = os.Mkdir(root+"/service", 0700); err != nil {
		return err
	}
	for _, pid := range strings.Fields(members) {
		if err = os.WriteFile(root+"/service/cgroup.procs", []byte(pid), 0600); err != nil {
			return err
		}
	}
	if err = os.WriteFile(root+"/cgroup.subtree_control", []byte("+memory +cpu +pids"), 0600); err != nil {
		return err
	}
	// 启动即做完整的创建、控制和销毁测试，缺少任何一项均拒绝启动。
	g := group(root + "/selftest")
	if err = g.create(); err != nil {
		return err
	}
	return g.drain()
}

type group string

func (g group) create() error {
	if err := os.Mkdir(string(g), 0700); err != nil {
		return err
	}
	for key, value := range limits {
		if err := set(string(g)+"/"+key, value); err != nil {
			return err
		}
	}
	return nil
}

// PID 仅用于在本组内判断 bwrap 是否还活着，不按 PID 向外发送信号。
func (g group) contains(pid string) (bool, error) {
	procs, err := read(string(g) + "/cgroup.procs")
	for _, p := range strings.Fields(procs) {
		if p == pid {
			return true, nil
		}
	}
	return false, err
}

func (g group) counter(file, key string) (int, error) {
	data, err := read(string(g) + "/" + file)
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(data, "\n") {
		if v, ok := strings.CutPrefix(line, key+" "); ok {
			return strconv.Atoi(v)
		}
	}
	return 0, fmt.Errorf("缺少 %s/%s", file, key)
}

// cgroup.kill 是异步的。只有内核确认整个子树已空，才允许发布完成状态。
func (g group) drain() error {
	if err := os.WriteFile(string(g)+"/cgroup.kill", []byte("1"), 0600); err != nil {
		return err
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		n, err := g.counter("cgroup.events", "populated")
		if err != nil {
			return err
		}
		if n == 0 {
			return os.Remove(string(g))
		}
		time.Sleep(10 * time.Millisecond)
	}
	return errors.New("无法确认任务组已清空")
}
