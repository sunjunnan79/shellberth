package gateway

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"shellberth/gateway/internal/config"
	"shellberth/gateway/internal/execd"
)

const (
	fileTimeout = 10
	fileInput   = "/tmp/tool-input"
	fileOutput  = "/tmp/tool-output"
)

type fault struct {
	status        int
	code, message string
}

func (f fault) Error() string { return f.message }

var (
	badPath     = fault{400, "invalid_path", "请使用有效的工作区文件路径"}
	forbidden   = fault{403, "forbidden_path", "该路径不可执行此文件操作"}
	notFound    = fault{404, "file_not_found", "文件不存在"}
	tooBig      = fault{413, "payload_too_large", "文件超过 1 MiB"}
	invalidType = fault{422, "invalid_file_type", "文件工具仅处理普通文件"}
)

func (s *server) bash(w http.ResponseWriter, r *http.Request, user config.User) {
	var input struct {
		Command string `json:"command"`
		Timeout *int   `json:"timeout_seconds"`
	}
	if !decode(w, r, &input, 6*config.MaxCommand+4096) {
		return
	}
	seconds := 30
	if input.Timeout != nil {
		seconds = *input.Timeout
	}
	if len(input.Command) > config.MaxCommand {
		writeError(w, 413, "payload_too_large", "Bash 命令超过 32 KiB")
		return
	}
	if strings.TrimSpace(input.Command) == "" || strings.ContainsRune(input.Command, 0) || seconds < 1 || seconds > 30 {
		writeError(w, 400, "invalid_command", "command 不能为空，timeout_seconds 须在 1 到 30 之间")
		return
	}
	s.withSession(w, r, user, true, seconds, func(ctx context.Context, id string) (any, error) {
		if err := s.shared.client.Upload(ctx, id, execd.Script, []byte(input.Command)); err != nil {
			return nil, err
		}
		// 以子 Bash 执行脚本，使脚本内的 exit、exec 和 trap 不会破坏
		// Execd 的控制 shell，也能保留脚本真实的退出码。
		code := execd.Bash
		// 从实际提交运行开始计算墙钟时间，超时后立即走独立的会话销毁路径。
		runCtx, cancel := context.WithTimeout(ctx, time.Duration(seconds)*time.Second)
		defer cancel()
		return s.shared.client.Run(runCtx, id, code, seconds)
	})
}

type fileArgs struct {
	Path     string  `json:"path"`
	Encoding string  `json:"encoding"`
	Content  *string `json:"content"`
}

func (s *server) readFile(w http.ResponseWriter, r *http.Request, user config.User) {
	var input struct {
		Path     string `json:"path"`
		Encoding string `json:"encoding"`
	}
	if !decode(w, r, &input, 8192) {
		return
	}
	if input.Encoding == "" {
		input.Encoding = "utf8"
	}
	if input.Encoding != "utf8" && input.Encoding != "base64" {
		writeError(w, 400, "invalid_encoding", "encoding 须为 utf8 或 base64")
		return
	}
	path, err := filePath(input.Path, false)
	if err != nil {
		s.respondOperationError(w, user, err)
		return
	}
	s.withSession(w, r, user, false, fileTimeout, func(ctx context.Context, id string) (any, error) {
		if err := s.fileCommand(ctx, id, "read", path); err != nil {
			return nil, err
		}
		data, err := s.shared.client.Download(ctx, id, fileOutput)
		if err != nil {
			return nil, err
		}
		content := string(data)
		if input.Encoding == "base64" {
			content = base64.StdEncoding.EncodeToString(data)
		} else if !utf8.Valid(data) {
			return nil, fault{422, "invalid_utf8", "该文件不是有效的 UTF-8，请改用 base64"}
		}
		return map[string]any{"path": path, "encoding": input.Encoding, "content": content, "bytes": len(data)}, nil
	})
}

func (s *server) writeFile(w http.ResponseWriter, r *http.Request, user config.User) {
	var input fileArgs
	if !decode(w, r, &input, 6*config.MaxFile+8192) {
		return
	}
	if input.Content == nil {
		writeError(w, 400, "invalid_content", "请提供 content，可以为空字符串")
		return
	}
	path, err := filePath(input.Path, true)
	if err != nil {
		s.respondOperationError(w, user, err)
		return
	}
	data := []byte(*input.Content)
	switch input.Encoding {
	case "", "utf8":
	case "base64":
		data, err = base64.StdEncoding.Strict().DecodeString(*input.Content)
		if err != nil {
			writeError(w, 400, "invalid_content", "content 不是有效的 Base64")
			return
		}
	default:
		writeError(w, 400, "invalid_encoding", "encoding 须为 utf8 或 base64")
		return
	}
	if len(data) > config.MaxFile {
		s.respondOperationError(w, user, tooBig)
		return
	}
	s.withSession(w, r, user, false, fileTimeout, func(ctx context.Context, id string) (any, error) {
		if err := s.shared.client.Upload(ctx, id, fileInput, data); err != nil {
			return nil, err
		}
		if err := s.fileCommand(ctx, id, "write", path); err != nil {
			return nil, err
		}
		return map[string]any{"path": path, "bytes": len(data)}, nil
	})
}

func filePath(raw string, write bool) (string, error) {
	if raw == "" || len(raw) > 1024 || !utf8.ValidString(raw) ||
		strings.ContainsRune(raw, '\\') || strings.IndexFunc(raw, unicode.IsControl) >= 0 {
		return "", badPath
	}
	parts := strings.Split(strings.TrimPrefix(raw, "/"), "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." || len(part) > 255 {
			return "", badPath
		}
	}
	if !strings.HasPrefix(raw, "/") {
		return execd.Workspace + "/" + raw, nil
	}
	if len(parts) > 1 && (parts[0] == "workspace" || (parts[0] == "official" && !write)) {
		return raw, nil
	}
	return "", forbidden
}

func (s *server) fileCommand(ctx context.Context, id, op, path string) error {
	// 复用 Bash 工具的上传和执行入口。文件字节独立传输，避免二进制被 Shell 解析。
	if err := s.shared.client.Upload(ctx, id, execd.Script, fileScript(op, path)); err != nil {
		return err
	}
	result, err := s.shared.client.Run(ctx, id, execd.Bash, fileTimeout)
	if err != nil {
		return err
	}
	switch result.ExitCode {
	case 0:
		return nil
	case 3:
		return notFound
	case 4:
		return forbidden
	case 6:
		return invalidType
	default:
		return errors.New("会话内文件操作失败")
	}
}

func (s *server) respondOperationError(w http.ResponseWriter, user config.User, err error) {
	var problem fault
	switch {
	case errors.As(err, &problem):
		writeError(w, problem.status, problem.code, problem.message)
	case errors.Is(err, execd.ErrTimeout), errors.Is(err, context.DeadlineExceeded):
		writeError(w, 504, "execution_timeout", "操作执行超时")
	case errors.Is(err, execd.ErrTooBig):
		writeError(w, tooBig.status, tooBig.code, tooBig.message)
	case errors.Is(err, context.Canceled):
		// HTTP 对端已断开，withSession 仍负责销毁内部会话。
	default:
		s.log.Warn("隔离操作失败", "user", user.ID, "error", err)
		writeError(w, 502, "execution_failed", "隔离执行或文件操作失败")
	}
}
