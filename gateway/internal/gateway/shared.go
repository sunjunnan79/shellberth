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
	"time"

	"shellberth/gateway/internal/config"
	"shellberth/gateway/internal/execd"
)

var leaseName = regexp.MustCompile("^lease-[0-9]+$")

type sharedWorkspaces struct {
	directory *directory
	client    *execd.Client
}

type workspaceLease struct {
	dir, source string
	view        net.Conn
}

func (l *workspaceLease) remove() error {
	if l.view != nil {
		l.view.Close()
	}
	return os.RemoveAll(l.dir)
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
	defer lease.view.Close()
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
