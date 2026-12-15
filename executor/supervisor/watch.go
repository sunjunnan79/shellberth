package main

import (
	"bufio"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"strconv"
	"syscall"
	"time"
)

// 由内核取得本地套接字对端的身份。PID 不从网关或命令参数读取。
func peer(c *net.UnixConn) (string, error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return "", err
	}
	var cred *syscall.Ucred
	var sockErr error
	err = raw.Control(func(fd uintptr) {
		cred, sockErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	})
	if err != nil || sockErr != nil || cred == nil || cred.Uid != 0 {
		return "", errors.New("不可信启动入口")
	}
	return strconv.Itoa(int(cred.Pid)), nil
}

func supervise(c *net.UnixConn) {
	defer c.Close()
	c.SetDeadline(time.Now().Add(3 * time.Second))
	pid, err := peer(c)
	if err != nil {
		return
	}
	input := bufio.NewScanner(c)
	if !input.Scan() || !namePattern.MatchString(input.Text()) {
		return
	}
	name := input.Text()
	dir, err := os.Open(shared + name)
	if err != nil {
		return
	}
	defer dir.Close()
	// 使用目录描述符固定本次租约，即使网关重启并删除旧目录也不会写入新租约。
	path := fmt.Sprintf("/proc/self/fd/%d/", dir.Fd())
	if !held(dir) {
		return
	}
	g := group(root + "/" + name)
	if err = g.create(); err != nil {
		log.Fatal("创建资源组失败: ", err)
	}
	outcome := "failed"
	defer func() {
		if err := g.drain(); err != nil {
			log.Fatal("资源组清理失败，停止执行器: ", err)
		}
		// 只在清空确认后原子发布。网关收到确认后才释放工作区。
		if err := os.WriteFile(path+"result.tmp", []byte(outcome), 0600); err == nil {
			err = os.Rename(path+"result.tmp", path+"result")
			if err != nil && !os.IsNotExist(err) {
				log.Print(err)
			}
		}
		if outcome != "ok" {
			log.Printf("任务 %s 回收完成: %s", name, outcome)
		}
	}()
	if _, err = c.Write([]byte("+")); err != nil || !input.Scan() || input.Text() != "ok" {
		return
	}
	if joined, err := g.contains(pid); err != nil || !joined {
		return
	}
	if err = os.WriteFile(path+"ready", []byte("1"), 0600); err != nil {
		return
	}
	if _, err = c.Write([]byte("+")); err != nil {
		return
	}
	c.Close()
	outcome = watch(g, pid, dir, path)
}

// 网关在租约存活期持有目录独占锁，退出时内核自动释放，无需心跳服务。
func held(dir *os.File) bool {
	return errors.Is(syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB), syscall.EWOULDBLOCK)
}

// 启动阶段单独限时。业务请求只允许声明一次时长，后续修改不能延长期限。
// 即使网关断开且 Execd 尚未回收会话，计时器仍在目标组外独立运行。
func watch(g group, pid string, dir *os.File, path string) string {
	deadline := time.Now().Add(12 * time.Second)
	started := false
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for now := range tick.C {
		if !held(dir) {
			return "abandoned"
		}
		if !now.Before(deadline) {
			return "timeout"
		}
		if !started {
			raw, err := read(path + "run")
			if err == nil {
				seconds, err := strconv.Atoi(raw)
				if err != nil || seconds < 1 || seconds > 30 {
					return "failed"
				}
				deadline = now.Add(time.Duration(seconds) * time.Second)
				started = true
			} else if !os.IsNotExist(err) {
				return "failed"
			}
		}
		active, err := g.contains(pid)
		if err != nil {
			return "failed"
		}
		if !active {
			kills, err := g.counter("memory.events", "oom_kill")
			if err != nil {
				return "failed"
			}
			if kills > 0 {
				return "oom"
			}
			if !started {
				return "failed"
			}
			return "ok"
		}
	}
	return "failed"
}
