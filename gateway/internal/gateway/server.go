package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"shellberth/gateway/internal/config"
)

type server struct {
	tokens *tokenStore
	shared *sharedWorkspaces
	limits limits
	log    *slog.Logger
}

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	s.tokens = newTokenStore()
	mux.HandleFunc("POST /v1/users", s.manageUser)
	mux.HandleFunc("POST /v1/users/rotate-key", s.manageUser)
	mux.HandleFunc("POST /v1/auth/token", s.issueToken)
	mux.HandleFunc("DELETE /v1/auth/token", s.revokeToken)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 200, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", s.ready)
	mux.HandleFunc("POST /v1/tools/bash", s.tool("bash", s.bash))
	mux.HandleFunc("POST /v1/tools/file/read", s.tool("file_read", s.readFile))
	mux.HandleFunc("POST /v1/tools/file/write", s.tool("file_write", s.writeFile))
	return mux
}

func newServer(cfg config.Config, log *slog.Logger) *server {
	s := &server{
		log: log,
		limits: limits{
			global: cfg.Global, perUser: cfg.PerUser, rate: float64(cfg.Rate),
			burst: float64(cfg.Burst), users: make(map[string]*userLimit),
		},
	}
	return s
}

func (s *server) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.shared.client.Ready(ctx); err != nil {
		writeError(w, 503, "executor_unavailable", "隔离执行服务尚未就绪")
		return
	}
	c, err := acquireView("ping")
	if err != nil {
		writeError(w, 503, "workspace_unavailable", "存储服务尚未就绪")
		return
	}
	c.Close()
	writeJSON(w, 200, map[string]string{"status": "ready"})
}

func decode(w http.ResponseWriter, r *http.Request, input any, max int64) bool {
	r.Body = http.MaxBytesReader(w, r.Body, max)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	err := decoder.Decode(input)
	if err == nil {
		var trailing any
		if err = decoder.Decode(&trailing); errors.Is(err, io.EOF) {
			return true
		}
	}
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		writeError(w, 413, "payload_too_large", "请求体超过大小限制")
	} else {
		writeError(w, 400, "invalid_json", "请求体须为符合工具定义的 JSON 对象")
	}
	return false
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]string{"code": code, "message": message})
}

// withSession 负责完整调用生命周期。先收回执行会话，再释放并发名额，
// 防止同一用户的新请求与仍在退出的命令并行修改工作区。
func (s *server) withSession(
	w http.ResponseWriter, r *http.Request, user config.User, bash bool, seconds int,
	operation func(context.Context, string) (any, error),
) {
	release, retry := s.limits.acquire(user.ID, bash, time.Now())
	if release == nil {
		w.Header().Set("Retry-After", strconv.Itoa(retry))
		writeError(w, 429, "rate_limited", "执行频率或并发数已达上限")
		return
	}
	// 请求结束只释放网关名额和工作区。进程清理始终由执行器负责。
	defer release()
	lease, err := s.shared.allocate(user)
	if err != nil {
		s.log.Warn("分配工作区租约失败", "user", user.ID, "error", err)
		writeError(w, 503, "workspace_unavailable", "无法分配临时工作区")
		return
	}
	defer func() {
		if err := lease.remove(); err != nil {
			s.log.Warn("清理临时工作区租约失败", "user", user.ID, "error", err)
		}
	}()
	owner, err := lockLease(lease.dir)
	if err != nil {
		writeError(w, 503, "workspace_unavailable", "工作区租约不可用")
		return
	}
	defer owner.Close()
	ctx, cancel := context.WithTimeout(r.Context(), time.Duration(seconds+8)*time.Second)
	defer cancel()
	if ctx.Err() != nil {
		return
	}
	started := time.Now()
	// 创建请求一旦发出，网关继续等待会话标识，即使外部调用者已断开。
	// 拿到标识后仍执行清理，避免失去一个已创建会话的引用。
	createCtx, cancelCreate := context.WithTimeout(context.WithoutCancel(ctx), 8*time.Second)
	id, err := s.shared.client.CreateLease(createCtx, user, lease.source)
	cancelCreate()
	if err != nil {
		s.log.Warn("创建隔离会话失败", "user", user.ID, "error", err)
		writeError(w, 503, "executor_unavailable", "无法创建隔离会话")
		return
	}
	w.Header().Set("Server-Timing", "session;dur="+strconv.FormatInt(time.Since(started).Milliseconds(), 10))
	var result any
	runErr := admit(lease.dir, seconds)
	if runErr == nil {
		result, runErr = operation(ctx, id)
	}

	// 网关只请求一次逻辑会话删除。若请求失败，放弃租约让 Executor 独立回收，
	// 不重试操作，也不因单次清理异常退出整个网关。
	deleteStart := time.Now()
	deleteErr := s.deleteSession(id)
	if deleteErr != nil {
		s.log.Warn("隔离会话删除未确认", "session", id, "error", deleteErr)
		_ = owner.Close()
	}
	finished := receipt(lease.dir)
	w.Header().Add("Server-Timing", "delete;dur="+strconv.FormatInt(time.Since(deleteStart).Milliseconds(), 10))
	if deleteErr != nil {
		writeError(w, 503, "cleanup_pending", "会话删除未确认，文件修改可能已生效")
		return
	}
	// OOM 或超时可能先表现为执行流断开，优先返回监督进程记录的原因。
	if finished != nil {
		runErr = finished
	}
	if err := releaseView(lease.view); err != nil && runErr == nil {
		writeError(w, 503, "workspace_unavailable", "工作区释放未确认，文件可能已修改")
		return
	}
	if runErr != nil {
		s.respondOperationError(w, user, runErr)
		return
	}
	writeJSON(w, 200, result)
}

func (s *server) deleteSession(id string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return s.shared.client.Delete(ctx, id)
}
