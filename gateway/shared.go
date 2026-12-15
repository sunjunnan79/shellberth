package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"shellberth/gateway/internal/config"
	"shellberth/gateway/internal/execd"
	"shellberth/gateway/internal/gateway"
)

const (
	linuxTmpfsMagic = 0x01021994
	linuxRamfsMagic = 0x858458f6
)

type lockedHandler struct {
	http.Handler
	locks []*os.File // 持有文件描述符，锁在该调度进程退出时释放。
}

func sharedGateway(cfg config.Config, log *slog.Logger) (http.Handler, error) {
	// 旧部署若要求 Vault，禁止无提示改用本地包装密钥。
	if os.Getenv("VAULT_ADDR") != "" {
		return nil, errors.New("用户登记仅支持本地包装密钥，请先迁移 Vault 部署")
	}
	var mount syscall.Statfs_t
	if err := syscall.Statfs(execd.SharedRoot, &mount); err != nil {
		return nil, err
	}
	info, err := os.Lstat(execd.SharedRoot)
	if err != nil {
		return nil, err
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	if (mount.Type != linuxTmpfsMagic && mount.Type != linuxRamfsMagic) ||
		!info.IsDir() || info.Mode().Perm() != 0700 || !ok || owner.Uid != 0 {
		return nil, errors.New("租约控制目录必须位于 root 独占的 0700 内存文件系统")
	}
	if err := verifySwapPolicy(mount.Type == linuxRamfsMagic); err != nil {
		return nil, err
	}
	lock, err := lockExclusive(filepath.Join(execd.SharedRoot, ".broker.lock"))
	if err != nil {
		return nil, err
	}
	held := &lockedHandler{locks: []*os.File{lock}}
	success := false
	defer func() {
		if !success {
			for _, file := range held.locks {
				_ = file.Close()
			}
		}
	}()
	// 直连专用控制网络，地址不允许由工具请求指定。管理令牌与用户凭据分离。
	token, err := os.ReadFile("/run/execd-secret/token")
	if err != nil {
		return nil, err
	}
	defer clear(token)
	client, err := execd.New("http://executor:44772", strings.TrimSpace(string(token)))
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	if err := gateway.CleanSharedStartup(ctx, client); err != nil {
		return nil, fmt.Errorf("共享执行器启动自检失败: %w", err)
	}
	// 所有账户共用一个登记卷，独占锁在网关退出时释放。
	if err := os.Chmod("/registry", 0700); err != nil {
		return nil, err
	}
	registry, err := lockExclusive("/registry/.writer.lock")
	if err != nil {
		return nil, err
	}
	held.locks = append(held.locks, registry)
	held.Handler, err = gateway.NewShared(cfg, client, log)
	if err != nil {
		return nil, err
	}
	success = true
	return held, nil
}

func verifySwapPolicy(ramfs bool) error {
	limit, err := os.ReadFile("/sys/fs/cgroup/memory.swap.max")
	if err != nil || strings.TrimSpace(string(limit)) != "0" {
		return errors.New("共享工作区服务要求关闭容器 cgroup 的 swap")
	}
	if ramfs {
		// ramfs 文件页没有后备存储，适用于不支持 tmpfs noswap 的内核。
		return nil
	}
	mountInfo, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return err
	}
	for _, line := range strings.Split(string(mountInfo), "\n") {
		identity, options, ok := strings.Cut(line, " - ")
		fields := strings.Fields(identity)
		if ok && len(fields) >= 5 && fields[4] == execd.SharedRoot &&
			strings.Contains(","+strings.TrimSpace(options)+",", ",noswap,") {
			return nil
		}
	}
	swaps, err := os.ReadFile("/proc/swaps")
	if err != nil {
		return err
	}
	if !strings.Contains(strings.TrimSpace(string(swaps)), "\n") {
		return nil
	}
	return errors.New("租约控制卷缺少 noswap 且宿主机有活动 swap")
}

func lockExclusive(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}
