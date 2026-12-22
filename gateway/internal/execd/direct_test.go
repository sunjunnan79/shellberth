package execd

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"shellberth/gateway/internal/config"
	"testing"
)

// 直接向官方接口发出的请求必须始终包含私网认证、严格隔离和两条固定绑定。
// 使用测试服务器观察真实序列化结果，不依赖本机 Docker 环境。
func TestDirectSessionPolicy(t *testing.T) {
	t.Setenv("SHELLBERTH_SHARE_NET", "")
	const source = "/views/lease-1234"
	const id = "3d2a1b00-aaaa-aaaa-aaaa-1234567890ab"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != api+"/session" || r.Method != "POST" || r.Header.Get("X-EXECD-ACCESS-TOKEN") != "test-token" {
			t.Error("会话管理请求缺少认证或路由不正确")
		}
		var in struct {
			Profile  string
			UID, GID int
			Mode     string                `json:"uid_mode"`
			ShareNet *bool                 `json:"share_net"`
			Env      struct{ Mode string } `json:"env_passthrough"`
			Binds    []bindMount
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Error(err)
			return
		}
		if in.Profile != "strict" || in.UID != 10001 || in.GID != 10001 || in.Mode != "setpriv" || in.ShareNet == nil || *in.ShareNet || in.Env.Mode != "deny" {
			t.Error("隔离策略缺失")
		}
		if len(in.Binds) != 2 || in.Binds[0] != (bindMount{source, Workspace, false}) || in.Binds[1] != (bindMount{"/opt/shellberth/official", Official, true}) {
			t.Error("工作区或官方目录绑定不正确")
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"session_id": id})
	}))
	defer server.Close()
	if _, err := New(server.URL, ""); err == nil {
		t.Fatal("接受了空管理令牌")
	}
	client, err := New(server.URL, "test-token")
	if err != nil {
		t.Fatal(err)
	}
	got, err := client.CreateLease(context.Background(), config.User{UID: 10001, GID: 10001}, source)
	if err != nil || got != id {
		t.Fatal(got, err)
	}
}

// 网络开关在客户端初始化时读取，只有部署明确设置 true 才允许共享。
func TestNetworkOptIn(t *testing.T) {
	for _, value := range []string{"", "false", "invalid", "true"} {
		t.Setenv("SHELLBERTH_SHARE_NET", value)
		client, err := New("http://executor:44772", "test-token")
		if err != nil || client.shareNet != (value == "true") {
			t.Fatalf("网络配置 %q 未按预期生效: %v", value, err)
		}
	}
}

// 针对不合规参数，应在发出 HTTP 请求之前失败。
func TestDirectRejectsInvalidArguments(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("不应访问网络") }))
	defer server.Close()
	client, err := New(server.URL, "test-token")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := client.CreateLease(ctx, config.User{UID: 10001, GID: 10002}, "/views/lease-1234"); err == nil {
		t.Fatal("允许租户 UID 与 GID 不一致")
	}
	const id = "3d2a1b00-aaaa-aaaa-aaaa-1234567890ab"
	if _, err := client.CreateLease(ctx, config.User{UID: 10001, GID: 10001}, "/tmp"); err == nil {
		t.Fatal("允许非租约目录")
	}
	if err := client.Upload(ctx, id, "/workspace/other", nil); err == nil {
		t.Fatal("允许非固定上传路径")
	}
	if _, err := client.Download(ctx, id, "/workspace/other"); err == nil {
		t.Fatal("允许非固定下载路径")
	}
	if _, err := client.Run(ctx, id, Bash, 31); err == nil {
		t.Fatal("允许超限时长")
	}
	if _, err := client.Run(ctx, id, "pwd", 1); err == nil {
		t.Fatal("允许无保护入口")
	}
}
