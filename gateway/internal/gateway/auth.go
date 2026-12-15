package gateway

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"strings"
	"sync"
	"time"

	"shellberth/gateway/internal/config"
)

const (
	apiKeyHeader    = "OPEN-SANDBOX-API-KEY"
	tokenTTL        = 15 * time.Minute
	maxActiveTokens = 32
)

type digest = [sha256.Size]byte
type grant struct {
	user    config.User
	scopes  map[string]bool
	expires time.Time
}

// 单网关持有短期授权。只索引摘要，原始随机值仅在签发响应中返回一次。
// 反向索引让一个用户签发时最多检查自己的 32 项，不遍历其他租户。
type tokenStore struct {
	mu     sync.Mutex
	active map[digest]grant
	byUser map[string]map[digest]struct{}
	now    func() time.Time
}

func newTokenStore() *tokenStore {
	return &tokenStore{active: make(map[digest]grant), byUser: make(map[string]map[digest]struct{}), now: time.Now}
}

// 签发与撤销在同一把锁下更新两个索引。已过期的授权在查验时立即拒绝，
// 同一用户再次签发时回收剩余过期项，不需要额外的定时清理进程。
func (t *tokenStore) issue(user config.User, scopes map[string]bool) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	keys := t.byUser[user.ID]
	if keys == nil {
		keys = make(map[digest]struct{})
		t.byUser[user.ID] = keys
	}
	for key := range keys {
		if !now.Before(t.active[key].expires) {
			delete(keys, key)
			delete(t.active, key)
		}
	}
	if len(keys) >= maxActiveTokens {
		return ""
	}
	raw := base64.RawURLEncoding.EncodeToString(randBytes())
	key := sha256.Sum256([]byte(raw))
	keys[key] = struct{}{}
	t.active[key] = grant{user, scopes, now.Add(tokenTTL)}
	return raw
}

func randBytes() []byte {
	var b [32]byte
	rand.Read(b[:])
	return b[:]
}

// 拒绝多重身份来源。撤销与校验共享同一临界区，撤销后到达的请求无法获准。
func (t *tokenStore) lookup(r *http.Request, revoke bool) (grant, bool) {
	scheme, raw, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || len(r.Header.Values("Authorization")) != 1 || len(r.Header.Values(apiKeyHeader)) != 0 || len(r.Header.Values(adminHeader)) != 0 {
		return grant{}, false
	}
	key := sha256.Sum256([]byte(raw))
	t.mu.Lock()
	defer t.mu.Unlock()
	g, found := t.active[key]
	if !found {
		return grant{}, false
	}
	valid := t.now().Before(g.expires)
	if revoke || !valid {
		delete(t.active, key)
		delete(t.byUser[g.user.ID], key)
	}
	return g, valid
}

func (s *server) issueToken(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	hash := sha256.Sum256([]byte(r.Header.Get(apiKeyHeader)))
	d := s.shared.directory
	d.RLock()
	user, found := d.users[hash]
	d.RUnlock()
	if !found || len(r.Header.Values(apiKeyHeader)) != 1 || len(r.Header.Values("Authorization")) != 0 || len(r.Header.Values(adminHeader)) != 0 {
		w.Header().Set("WWW-Authenticate", "ApiKey")
		writeError(w, 401, "unauthorized", "需要有效的用户 API Key")
		return
	}
	// 不接受请求指定用户、UID、工作区或过期时间。默认允许三个工具，仍支持老调用方显式缩小权限。
	input := &struct {
		Scopes []string `json:"scopes"`
	}{Scopes: []string{"bash", "file_read", "file_write"}}
	if r.ContentLength != 0 && !decode(w, r, &input, 1024) {
		return
	}
	// 显式 null 或空列表不应意外扩大为全部权限。
	if input == nil || len(input.Scopes) == 0 {
		writeError(w, 400, "invalid_scope", "请省略权限参数或提供非空权限列表")
		return
	}
	scopes := make(map[string]bool)
	for _, name := range input.Scopes {
		if scopes[name] || (name != "bash" && name != "file_read" && name != "file_write") {
			writeError(w, 400, "invalid_scope", "工具权限未知或重复")
			return
		}
		scopes[name] = true
	}
	// 读取请求体时不占用登记锁。签发前再次检查，避免与轮换并发时签出旧密钥的令牌。
	d.RLock()
	if _, ok := d.users[hash]; !ok {
		d.RUnlock()
		writeError(w, 401, "unauthorized", "用户 API Key 已失效")
		return
	}
	raw := s.tokens.issue(user, scopes)
	d.RUnlock()
	if raw == "" {
		w.Header().Set("Retry-After", "60")
		writeError(w, 429, "token_limit", "该用户有效令牌已达到上限，请复用或撤销已有令牌")
		return
	}
	writeJSON(w, 200, map[string]any{"access_token": raw, "token_type": "Bearer", "expires_in": int(tokenTTL / time.Second), "scopes": input.Scopes})
}

func (s *server) revokeToken(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if _, ok := s.tokens.lookup(r, true); !ok {
		denyBearer(w)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func denyBearer(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	writeError(w, 401, "unauthorized", "需要有效的 Bearer 令牌")
}

// 在加载工作区和占用并发名额之前检查工具权限。
func (s *server) tool(scope string, next func(http.ResponseWriter, *http.Request, config.User)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		g, ok := s.tokens.lookup(r, false)
		if !ok {
			denyBearer(w)
			return
		}
		if !g.scopes[scope] {
			writeError(w, 403, "insufficient_scope", "令牌未授权该工具")
			return
		}
		next(w, r, g.user)
	}
}
