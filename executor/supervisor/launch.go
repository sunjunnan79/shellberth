package main

import (
	"errors"
	"net"
	"os"
	"regexp"
	"strings"
	"syscall"
	"time"
)

const shared = "/run/workspace-shared/"

var sourcePattern = regexp.MustCompile("^" + shared + "(lease-[0-9]+)/plain$")
var namePattern = regexp.MustCompile("^lease-[0-9]+$")

// 只解析网关固定的工作区绑定。启动探测没有工作区，业务请求还必须通过
// 网关的 ready 确认，避免上游参数格式变化时无配额地执行用户脚本。
func parseLease(args []string) (string, bool, error) {
	view := false
	name := ""
	for i := 0; i+2 < len(args); i++ {
		if args[i] != "--bind" || args[i+2] != "/workspace" {
			continue
		}
		// 业务和启动自检都直接绑定传播过来的 FUSE 目录。
		// 仅保留独立资源测试所用的内存目录格式。
		source := args[i+1]
		if strings.HasPrefix(source, "/views/") {
			id := strings.TrimPrefix(source, "/views/")
			if name != "" || !namePattern.MatchString(id) {
				return "", false, errors.New("无效的工作区视图")
			}
			name = id
			view = true
			continue
		}
		m := sourcePattern.FindStringSubmatch(source)
		if m == nil || name != "" {
			return "", false, errors.New("非法或重复的工作区绑定")
		}
		name = m[1]
	}
	return name, view, nil
}

func launch(args []string) error {
	name, view, err := parseLease(args)
	if err != nil {
		return err
	}
	if name != "" {
		// 资源测试直接使用内存目录，没有 /views 路径。
		if view {
			if err := checkView(name); err != nil {
				return err
			}
		}
		if err := join(name); err != nil {
			return err
		}
	}
	// 原地替换进程，保留 Execd 的进程组、标准流和会话生命周期文件描述符。
	const real = "/usr/local/bin/bwrap"
	return syscall.Exec(real, append([]string{real}, args...), os.Environ())
}

// 两次握手分开授权和确认。只有本进程能迁移自己，避免按过期 PID 移动别的任务。
func join(name string) error {
	c, err := net.DialTimeout("unix", socket, 2*time.Second)
	if err != nil {
		return err
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err = c.Write([]byte(name + "\n")); err != nil {
		return err
	}
	var ack [1]byte
	if _, err = c.Read(ack[:]); err != nil || ack[0] != '+' {
		return errors.New("资源组未获准")
	}
	if err = os.WriteFile(root+"/"+name+"/cgroup.procs", []byte("0"), 0600); err != nil {
		return err
	}
	if _, err = c.Write([]byte("ok\n")); err != nil {
		return err
	}
	if _, err = c.Read(ack[:]); err != nil || ack[0] != '+' {
		return errors.New("资源组未确认")
	}
	return nil
}
