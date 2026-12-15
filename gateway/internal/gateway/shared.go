package gateway

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"

	"shellberth/gateway/internal/config"
	"shellberth/gateway/internal/execd"
)

var leaseName = regexp.MustCompile("^lease-[0-9]+$")

type sharedWorkspaces struct {
	// bwrap 递归绑定根目录时，其他请求不能撤销 Execd 的命名空间或 Storage 的
	// 工作区挂载。创建之间可并行，命令运行期间不持锁。启动探针在监听前独占运行。
	mounts    sync.RWMutex
	directory *directory
	client    *execd.Client
}

type workspaceLease struct {
	dir, source string
	view        net.Conn
}

// 创建请求发出后，即使调用方断开也要取回会话标识，以便后续清理。
// 读锁只覆盖创建阶段，多个租户可以同时等待各自的 Bubblewrap 就绪。
func (s *sharedWorkspaces) createSession(ctx context.Context, user config.User, source string) (string, error) {
	createCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 8*time.Second)
	defer cancel()
	s.mounts.RLock()
	defer s.mounts.RUnlock()
	return s.client.CreateLease(createCtx, user, source)
}

// 等待正在创建的会话完成绑定后，再开始计算 Execd 删除操作的超时。
func (s *sharedWorkspaces) deleteSession(id string) error {
	s.mounts.Lock()
	defer s.mounts.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return s.client.Delete(ctx, id)
}

// 即使创建失败或调用方取消，也等待 Storage 完成卸载，避免异步断连清理与后续创建重叠。
func (s *sharedWorkspaces) release(l *workspaceLease) error {
	if l.view == nil {
		return nil
	}
	s.mounts.Lock()
	defer s.mounts.Unlock()
	// 正常路径在回包前确认，提前退出时由 defer 兜底。每份租约只能归还一次。
	conn := l.view
	l.view = nil
	defer conn.Close()
	return releaseView(conn)
}

// NewShared 保持全局并发和速率限制，同一用户保留单写者限制。
// 密钥由独立存储层持有，Execd 只拿到本次隔离会话的目录挂载。
func NewShared(cfg config.Config, client *execd.Client, log *slog.Logger) (http.Handler, error) {
	s := newServer(cfg, log)
	admin, err := os.ReadFile("/run/gateway-secrets/admin.key")
	if err != nil {
		return nil, err
	}
	defer clear(admin)
	d, err := openDirectory("/registry", provision, admin)
	if err != nil {
		return nil, err
	}
	s.shared = &sharedWorkspaces{client: client, directory: d}
	return s.routes(), nil
}

// CleanSharedStartup 在网关获得唯一调度锁后运行。无法确认旧会话已销毁时，
// 网关不对外服务。只清理此前由本服务生成的 tmpfs 租约目录。
func CleanSharedStartup(ctx context.Context, client *execd.Client) error {
	if err := client.Ready(ctx); err != nil {
		return err
	}
	if err := client.ReapSessions(ctx); err != nil {
		return err
	}
	entries, err := os.ReadDir(execd.SharedRoot)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if leaseName.MatchString(entry.Name()) {
			if err := os.RemoveAll(filepath.Join(execd.SharedRoot, entry.Name())); err != nil {
				return err
			}
		}
	}
	// 在开始接收请求前独占临时目录，自检身份不登记、不签发凭据、不读写租户数据。
	return probeShared(ctx, client, config.User{UID: 10000, GID: 10000})
}

func probeShared(ctx context.Context, client *execd.Client, user config.User) (err error) {
	dir, err := os.MkdirTemp(execd.SharedRoot, "lease-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	owner, err := lockLease(dir)
	if err != nil {
		return err
	}
	defer owner.Close()
	lease, err := requestView(dir, user, "probe")
	if err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, releaseView(lease.view), lease.view.Close())
	}()
	id, err := client.CreateLease(ctx, user, lease.source)
	if err != nil {
		return err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		err = errors.Join(err, client.Delete(cleanup, id))
		if err == nil {
			err = receipt(dir)
		}
	}()
	if err := admit(dir, 4); err != nil {
		return err
	}
	result, err := client.Run(ctx, id, execd.Probe(user.UID), 4)
	if err != nil {
		return err
	}
	if result.ExitCode != 0 {
		return errors.New("隔离会话未通过 UID、mount namespace、seccomp 或 Landlock 自检: " + result.Output)
	}
	return nil
}

func (s *sharedWorkspaces) allocate(user config.User) (*workspaceLease, error) {
	d := s.directory
	d.RLock()
	rec := d.records[user.ID]
	d.RUnlock()
	if rec.UID != user.UID || !validHandle.MatchString(rec.Handle) {
		return nil, errors.New("工作区身份无效")
	}
	dir, err := os.MkdirTemp(execd.SharedRoot, "lease-")
	if err != nil {
		return nil, err
	}
	lease, err := requestView(dir, user, rec.Handle)
	if err != nil {
		_ = os.RemoveAll(dir)
	}
	return lease, err
}

// 网关不挂载明文，只传递由服务端生成的租约名和身份。
func requestView(dir string, user config.User, handle string) (*workspaceLease, error) {
	name := filepath.Base(dir)
	if err := os.WriteFile(filepath.Join(dir, "uid"), []byte(fmt.Sprint(user.UID)), 0600); err != nil {
		return nil, err
	}
	conn, err := acquireView(fmt.Sprintf("%d %s %s", user.UID, handle, name))
	if err != nil {
		return nil, err
	}
	return &workspaceLease{dir: dir, source: "/views/" + name, view: conn}, nil
}
