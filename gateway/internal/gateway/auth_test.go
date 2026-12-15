package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"shellberth/gateway/internal/config"
)

// 仅走真实 HTTP 路由，授权成功后用非法工具参数止步于解码层，避免依赖执行器。
func TestSharedAuth(t *testing.T) {
	const endpoint = "/v1/auth/token"
	const read = "/v1/tools/file/read"
	const body = `{"scopes":["file_read"]}`
	// 测试通过管理员开户所用的登记逻辑创建身份。
	d, err := openDirectory(t.TempDir(), testProvision, []byte(strings.Repeat("a", 64)))
	if err != nil {
		t.Fatal(err)
	}
	s := newServer(config.Config{}, nil)
	s.shared = &sharedWorkspaces{directory: d}
	h := s.routes()
	create := func(id string) string {
		t.Helper()
		key, err := d.change(id, false, s.tokens)
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	keyA, keyB := create("alice"), create("bob")
	call := func(method, path, key, token, data string, status int) string {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(data))
		if key != "" {
			req.Header.Set(apiKeyHeader, key)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != status {
			t.Fatalf("%s %s: got %d want %d", method, path, w.Code, status)
		}
		if path == endpoint && w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("签发与撤销响应禁止缓存")
		}
		if status != 200 {
			return ""
		}
		var out struct {
			Token   string `json:"access_token"`
			Expires int    `json:"expires_in"`
		}
		if json.Unmarshal(w.Body.Bytes(), &out) != nil || len(out.Token) != 43 || out.Expires != 900 {
			t.Fatal("签发格式错误")
		}
		return out.Token
	}
	call("POST", endpoint, "", "", body, 401)
	call("POST", endpoint, "bad", "", body, 401)
	call("POST", endpoint, keyA, keyA, body, 401)
	call("POST", endpoint, keyA, "", "", 200)
	call("POST", endpoint, keyA, "", "{}", 200)
	for _, bad := range []string{"null", `{"scopes":null}`, `{"scopes":[]}`, `{"scopes":["admin"]}`, `{"scopes":["bash","bash"]}`, `{"scopes":["bash"],"user":"bob"}`} {
		call("POST", endpoint, keyA, "", bad, 400)
	}
	a := call("POST", endpoint, keyA, "", body, 200)
	b := call("POST", endpoint, keyB, "", body, 200)
	call("POST", endpoint, a, "", body, 401)
	call("POST", read, "", keyA, "", 401)
	call("POST", read, keyA, a, "", 401)
	call("POST", read, "", a, "", 400)
	call("POST", "/v1/tools/bash", "", a, "", 403)
	call("POST", "/v1/tools/file/write", "", a, "", 403)
	// 直接检查绑定关系，防止权限正确但路由到其他用户的工作区。
	req := httptest.NewRequest(http.MethodPost, read, nil)
	req.Header.Set("Authorization", "Bearer "+a)
	if g, ok := s.tokens.lookup(req, false); !ok || g.user.ID != "alice" {
		t.Fatal("凭据的用户绑定错误")
	}
	req.Header.Add("Authorization", "Bearer "+b)
	if _, ok := s.tokens.lookup(req, false); ok {
		t.Fatal("不能接受多重身份")
	}
	call("DELETE", endpoint, "", a, "", 204)
	call("POST", read, "", a, "", 401)
	call("POST", read, "", b, "", 400)
	call("DELETE", endpoint, "", a, "", 401)
}

func TestGrantExpiryAndUserLimit(t *testing.T) {
	store := newTokenStore()
	now := time.Unix(100, 0)
	store.now = func() time.Time { return now }
	alice := config.User{ID: "alice"}
	token := store.issue(alice, nil)
	for i := 1; i < maxActiveTokens; i++ {
		store.issue(alice, nil)
	}
	if store.issue(alice, nil) != "" || store.issue(config.User{ID: "bob"}, nil) == "" {
		t.Fatal("签发配额应按用户隔离")
	}
	now = now.Add(tokenTTL)
	req := httptest.NewRequest("POST", "/", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	if _, ok := store.lookup(req, false); ok {
		t.Fatal("到期边界不能继续使用")
	}
	if store.issue(alice, nil) == "" || len(store.byUser["alice"]) != 1 {
		t.Fatal("未回收过期名额")
	}
}
