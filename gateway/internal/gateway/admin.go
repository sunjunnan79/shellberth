package gateway

import (
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"net/http"
)

const adminHeader = "X-Sandbox-Admin-Key"

// 管理凭据独立于用户 API Key 和执行器令牌。接口只接受业务用户标识，
// 客户端不能控制 UID、密钥、工作目录或挂载路径。
func (s *server) manageUser(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	d := s.shared.directory
	hash := sha256.Sum256([]byte(r.Header.Get(adminHeader)))
	if len(r.Header.Values(adminHeader)) != 1 || len(r.Header.Values(apiKeyHeader)) != 0 ||
		len(r.Header.Values("Authorization")) != 0 || subtle.ConstantTimeCompare(hash[:], d.admin[:]) != 1 {
		w.Header().Set("WWW-Authenticate", "ApiKey")
		writeError(w, 401, "unauthorized", "需要独立的管理员密钥")
		return
	}
	var input struct {
		ID string `json:"user_id"`
	}
	if !decode(w, r, &input, 1024) {
		return
	}
	if !validOwner.MatchString(input.ID) {
		writeError(w, 400, "invalid_user", "用户标识须以小写字母开头，限 1 到 31 位小写字母、数字或下划线")
		return
	}
	rotate := r.URL.Path == "/v1/users/rotate-key"
	raw, err := d.change(input.ID, rotate, s.tokens)
	switch {
	case errors.Is(err, errOccupied):
		writeError(w, 409, "user_exists", "用户已存在")
	case errors.Is(err, errMissing):
		writeError(w, 404, "user_not_found", "用户不存在")
	case err != nil:
		s.log.Error("更新用户失败", "user", input.ID, "error", err)
		writeError(w, 503, "registry_unavailable", "用户登记未能确认，请检查存储")
	default:
		status := http.StatusCreated
		if rotate {
			status = http.StatusOK
		}
		writeJSON(w, status, map[string]string{"user_id": input.ID, "api_key": raw})
	}
}

// 轮换后立即阻止旧令牌的新请求，已经进入执行阶段的命令按原有生命周期结束。
func (t *tokenStore) revokeUser(id string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for key := range t.byUser[id] {
		delete(t.active, key)
	}
	delete(t.byUser, id)
}
