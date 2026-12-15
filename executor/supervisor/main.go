// 同一个二进制承担容器入口和 bwrap 启动入口。网关不接触 cgroup 或进程号。
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const socket = "/run/supervisor.sock"

func main() {
	if filepath.Base(os.Args[0]) == "bwrap" {
		log.Fatal(launch(os.Args[1:]))
	}
	if err := serve(); err != nil {
		log.Fatal(err)
	}
}

func serve() error {
	token, err := read("/run/execd-secret/token")
	if err != nil {
		return err
	}
	if _, err := hex.DecodeString(token); err != nil || len(token) != 64 {
		return errors.New("Execd 管理令牌格式无效")
	}
	if err = setup(); err != nil {
		return err
	}
	// 仅执行器内的可信启动程序可连接。会话有独立 /run，控制套接字不进入挂载。
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		return err
	}
	defer listener.Close()
	if err = os.Chmod(socket, 0600); err != nil {
		return err
	}
	failed := make(chan error, 1)
	go func() {
		for {
			c, err := listener.AcceptUnix()
			if err != nil {
				failed <- err
				return
			}
			go supervise(c)
		}
	}()
	cmd := exec.Command("/opt/opensandbox/execd")
	cmd.Env = append(os.Environ(), fmt.Sprintf("EXECD_ACCESS_TOKEN=sha256:%x", sha256.Sum256([]byte(token))))
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(stop)
	if err = cmd.Start(); err != nil {
		return err
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	// 退出时关闭入口并清空剩余组。主进程异常退出由 docker-init 和容器重启策略兜底。
	defer func() {
		listener.Close()
		entries, _ := os.ReadDir(root)
		for _, entry := range entries {
			if entry.IsDir() && strings.HasPrefix(entry.Name(), "lease-") {
				if err := group(root + "/" + entry.Name()).drain(); err != nil && !os.IsNotExist(err) {
					log.Print(err)
				}
			}
		}
	}()
	select {
	case err := <-failed:
		return err
	case err := <-exited:
		return fmt.Errorf("Execd 异常退出: %v", err)
	case <-stop:
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-exited:
		case <-time.After(3 * time.Second):
			_ = cmd.Process.Kill()
			<-exited
		}
		return nil
	}
}
