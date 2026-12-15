package execd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"shellberth/gateway/internal/config"
)

const (
	api        = "/v1/isolated"
	Workspace  = "/workspace"
	Official   = "/official"
	SharedRoot = "/run/workspace-shared"
)

var (
	ErrTimeout  = errors.New("隔离执行超时")
	ErrTooBig   = errors.New("文件超过大小限制")
	sessionID   = regexp.MustCompile("^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$")
	leaseSource = regexp.MustCompile("^/views/lease-[0-9]+$")
)

type Client struct {
	base, token  string
	http         *http.Client
	mountChanges chan struct{}
}

func New(base, token string) (*Client, error) {
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return nil, errors.New("缺少有效的 Execd 管理令牌")
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") ||
		u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("EXECD_URL 必须是有效的 HTTP 服务地址")
	}
	return &Client{
		base: strings.TrimRight(base, "/"), token: token,
		mountChanges: make(chan struct{}, 1),
		http: &http.Client{
			Transport: &http.Transport{
				DialContext:           (&net.Dialer{Timeout: 3 * time.Second}).DialContext,
				ResponseHeaderTimeout: 8 * time.Second,
				IdleConnTimeout:       30 * time.Second,
			},
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

type statusError struct {
	method, endpoint string
	status           int
}

func (e *statusError) Error() string {
	return fmt.Sprintf("Execd %s %s 返回 HTTP %d", e.method, e.endpoint, e.status)
}

type bindMount struct {
	Source   string `json:"source"`
	Dest     string `json:"dest"`
	Readonly bool   `json:"readonly,omitempty"`
}

func (c *Client) Ready(ctx context.Context) error {
	var caps struct {
		Available  bool `json:"available"`
		Setpriv    bool `json:"setpriv_available"`
		PrivateNet bool `json:"setpriv_net_available"`
	}
	err := c.json(ctx, http.MethodGet, api+"/capabilities", nil, &caps)
	if err == nil && (!caps.Available || !caps.Setpriv || !caps.PrivateNet) {
		return errors.New("Execd 未启用 setpriv 和私有网络所需的隔离能力")
	}
	return err
}

// CreateLease 只接收工作区服务刚生成的临时根；请求 JSON 没有挂载来源字段。
func (c *Client) CreateLease(ctx context.Context, u config.User, source string) (string, error) {
	if !leaseSource.MatchString(source) || u.UID < 10000 || u.UID > 60000 || u.GID != u.UID {
		return "", errors.New("不符合格式的共享工作区租约")
	}
	return c.create(ctx, u, source)
}

func (c *Client) create(ctx context.Context, u config.User, source string) (string, error) {
	unlock, err := c.lockMountChanges(ctx)
	if err != nil {
		return "", err
	}
	defer unlock()
	input := map[string]any{
		"profile": "strict", "uid": u.UID, "gid": u.GID, "uid_mode": "setpriv",
		"share_net": false, "idle_timeout_seconds": 120,
		"env_passthrough": map[string]string{"mode": "deny"},
		"workspace":       map[string]string{"path": Workspace, "mode": "ro"},
		"binds": []bindMount{
			{Source: source, Dest: Workspace},
			{Source: "/opt/shellberth/official", Dest: Official, Readonly: true},
		},
	}
	var reply struct {
		ID string `json:"session_id"`
	}
	if err := c.json(ctx, http.MethodPost, api+"/session", input, &reply); err != nil {
		return "", err
	}
	if !sessionID.MatchString(reply.ID) {
		return "", errors.New("Execd 返回了无效会话标识")
	}
	return reply.ID, nil
}

// ReapSessions 仅在专用 Execd 的唯一调度者启动时执行。先销毁上一进程
// 留下的命名空间，再由工作区服务清理临时明文，不对运行中的用户做全局清理。
func (c *Client) ReapSessions(ctx context.Context) error {
	var reply struct {
		Sessions []struct {
			ID string `json:"session_id"`
		} `json:"sessions"`
	}
	if err := c.json(ctx, http.MethodGet, api+"/sessions", nil, &reply); err != nil {
		return err
	}
	for _, session := range reply.Sessions {
		if !sessionID.MatchString(session.ID) {
			return errors.New("Execd 返回了无效的待回收会话标识")
		}
		if err := c.Delete(ctx, session.ID); err != nil {
			return err
		}
	}
	return nil
}

func (c *Client) Delete(ctx context.Context, id string) error {
	if !sessionID.MatchString(id) {
		return errors.New("会话标识无效")
	}
	unlock, err := c.lockMountChanges(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	err = c.json(ctx, http.MethodDelete, sessionURL(id), nil, nil)
	var status *statusError
	if errors.As(err, &status) && status.status == http.StatusNotFound {
		return nil
	}
	return err
}

// bubblewrap 初始化时会递归绑定容器根目录，而 Execd 在创建和删除会话时
// 更新 /run/execd/namespaces 的挂载。并发删除可让正在重挂载的路径消失。
// 只串行化涉及挂载变更的调用，已创建会话的命令和文件操作仍可并行。
func (c *Client) lockMountChanges(ctx context.Context) (func(), error) {
	select {
	case c.mountChanges <- struct{}{}:
		return func() { <-c.mountChanges }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Upload 与 Download 只操作网关生成的会话临时文件名，用户文件路径交给
// 隔离会话内的 Bash 处理，避免将外部路径交给 Execd 的宿主文件代理。
func (c *Client) Upload(ctx context.Context, id, path string, content []byte) error {
	if !sessionID.MatchString(id) || (path != "/tmp/tool-input" && path != Script) || len(content) > config.MaxFile {
		return errors.New("会话上传参数无效")
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	meta, err := json.Marshal(map[string]any{"path": path, "mode": 600})
	if err != nil {
		return err
	}
	// 上游从 multipart.File 读取 metadata，因此它必须带 filename。
	header, err := writer.CreateFormFile("metadata", "metadata.json")
	if err != nil {
		return err
	}
	if _, err = header.Write(meta); err != nil {
		return err
	}
	part, err := writer.CreateFormFile("file", "payload")
	if err != nil {
		return err
	}
	if _, err = part.Write(content); err != nil {
		return err
	}
	if err = writer.Close(); err != nil {
		return err
	}
	res, err := c.request(ctx, http.MethodPost, sessionURL(id)+"/files/upload", writer.FormDataContentType(), &body)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	_, err = io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
	return err
}

func (c *Client) Download(ctx context.Context, id, path string) ([]byte, error) {
	if !sessionID.MatchString(id) || path != "/tmp/tool-output" {
		return nil, errors.New("会话下载参数无效")
	}
	query := url.Values{"path": {path}}
	res, err := c.request(ctx, http.MethodGet, sessionURL(id)+"/files/download?"+query.Encode(), "", nil)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	content, err := io.ReadAll(io.LimitReader(res.Body, config.MaxFile+1))
	if len(content) > config.MaxFile {
		return nil, ErrTooBig
	}
	return content, err
}

func (c *Client) json(ctx context.Context, method, endpoint string, input, output any) error {
	var body io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	res, err := c.request(ctx, method, endpoint, "application/json", body)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if output == nil {
		_, err = io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
		return err
	}
	return json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(output)
}

func (c *Client) request(ctx context.Context, method, endpoint, contentType string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.base+endpoint, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-EXECD-ACCESS-TOKEN", c.token)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	res, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		res.Body.Close()
		return nil, &statusError{method, endpoint, res.StatusCode}
	}
	return res, nil
}

func sessionURL(id string) string { return api + "/session/" + id }
