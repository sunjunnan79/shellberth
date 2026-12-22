#!/usr/bin/env bash
# 仅供测试环境使用。管理员创建两个随机账号，避免修改已有用户的密钥或文件。
set -euo pipefail
cd "$(dirname "$0")/.."
base="http://127.0.0.1:${SHELLBERTH_PORT:-18772}/v1"

# curl 通过标准输入读取鉴权头。Python 标准库仅负责 JSON 编解码。
post() {
    printf '%s\n' "$1" | curl -fsS --max-time 45 -H @- -H 'Content-Type: application/json' \
        -d "$3" "$base/$2"
}
field() { python3 -c 'import json,sys; print(json.load(sys.stdin)[sys.argv[1]])' "$1"; }
account() {
    local id key
    id=check_$(od -An -N10 -tx1 /dev/urandom | tr -d ' \n')
    key=$(post "X-Sandbox-Admin-Key: $(<.local/secure/admin.key)" users "{\"user_id\":\"$id\"}" | field api_key)
    echo "已创建验收用户 $id" >&2
    post "OPEN-SANDBOX-API-KEY: $key" auth/token '{}' | field access_token
}
owner=$(account)
other=$(account)
auth="Authorization: Bearer $owner"
# 对预期失败的请求只核对状态码，禁止把错误响应误当成成功。
expect() {
    local status
    status=$(printf '%s\n' "Authorization: Bearer $1" | curl -sS --max-time 45 -H @- \
        -H 'Content-Type: application/json' -o /dev/null -w '%{http_code}' -d "$3" "$base/tools/file/$2")
    [[ $status == "$4" ]] || { echo "$2 期望 HTTP $4，实际 $status" >&2; exit 1; }
}
run() {
    local body
    body=$(python3 -c 'import json,sys; print(json.dumps({"command":sys.stdin.read()}))')
    post "$auth" tools/bash "$body" | python3 -c '
import json,sys
r=json.load(sys.stdin)
if r["exit_code"]: sys.exit("会话检查失败")
print(r["output"],end="")'
}

post "$auth" tools/file/write '{"path":"check.txt","content":"hello ShellBerth"}' >/dev/null
# 在真实会话内检查网络、进程限额和只读挂载，核对固定权限和映射身份。
result=$(run <<'CHECK'
set -eu
test ! -e /run/execd-secret/token
test ! -e /run/supervisor.sock
test ! -e /run/jobs
test ! -w /sys/fs/cgroup
test -z "${EXECD_ACCESS_TOKEN:-}"
python3 -c 'import socket,os; assert (len(socket.if_nameindex())>1)==os.path.exists("/etc/shellberth-online")'
test "$(ulimit -Hc)" = 0
test "$(ulimit -Hn)" = 256
test "$(ulimit -Hu)" = 64
test "$(ulimit -Hf)" = 16384
test "$(ulimit -Ht)" = 30
test "$(ulimit -Hv)" = 1048576
# CLI 由部署方选装，基础镜像只需要保证默认地址和资源限制。
test "$CCNU_KB_BASE_URL" = https://ccnu-kb.muxixyz.com
if command -v kbctl >/dev/null; then kbctl --help >/dev/null; fi
test -e /opt/shellberth/isolation.toml
if cat /opt/shellberth/isolation.toml >/dev/null 2>&1; then exit 1; fi
test -d /official && test ! -w /official || exit 1
test "$(stat -c %a .)" = 700
test "$(stat -c %a check.txt)" = 600
test "$(stat -c %u check.txt)" = "$(id -u)"
test ! -r /views
test ! -e /keys
test ! -e /cipher
test ! -e /control/storage.sock
cat check.txt
CHECK
)
[[ $result == 'hello ShellBerth' ]]
expect "$other" read '{"path":"check.txt"}' 404
expect "$owner" write '{"path":"/official/check.txt","content":"x"}' 403
post "Authorization: Bearer $other" tools/file/write '{"path":"check.txt","content":"other"}' >/dev/null
content=$(post "$auth" tools/file/read '{"path":"check.txt"}' | field content)
[[ $content == 'hello ShellBerth' ]]
run <<< 'rm check.txt'
auth="Authorization: Bearer $other"
run <<< 'test "$(cat check.txt)" = other && rm check.txt'
echo '通过文件互读、固定权限、租户隔离、网络策略和资源限制验证'
