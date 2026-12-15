#!/usr/bin/env bash
# 只在第一次启动时创建服务凭据。已有部署缺少凭据时停止，避免生成新密钥覆盖旧数据。
set -euo pipefail
cd "$(dirname "$0")"
umask 077

# 仅在原生 Linux 的专用 /run 子目录上传播视图，不修改系统根目录的传播策略。
views=${SHELLBERTH_VIEWS_ROOT:-/run/shellberth-views}
if [[ $(uname -s) != Linux || $(docker info --format '{{.OperatingSystem}}') == *"Docker Desktop"* ]]; then
    echo '需要与 Docker Engine 同机的原生 Linux 共享挂载，Docker Desktop 不支持此部署方式' >&2
    exit 1
fi
if [[ ! -d $views || -L $views || $(stat -c %u:%g:%a "$views") != 0:0:700 ]] ||
   ! findmnt -n -o PROPAGATION -M "$views" | grep -qw shared; then
    echo "请先按 README 准备 root 独占的共享挂载点 $views" >&2
    exit 1
fi
export SHELLBERTH_VIEWS_ROOT="$views"
secrets=.local/secure
if [[ ! -d $secrets ]]; then
    mkdir -p .local
    mkdir "$secrets"
    # Go 网关直接读取 64 字节十六进制字符串，不保留行尾换行。
    for name in admin.key execd-shared.token; do
        openssl rand -hex 32 | tr -d '\r\n' > "$secrets/$name"
    done
    password=$(openssl rand -hex 32 | tr -d '\r\n')
    printf 'MINIO_ROOT_USER=shellberth\nMINIO_ROOT_PASSWORD=%s\n' "$password" > "$secrets/minio.env"
    unset password
fi
for name in admin.key execd-shared.token minio.env; do
    [[ -s $secrets/$name ]] || { echo "请恢复缺失的 $secrets/$name" >&2; exit 1; }
done

for name in admin.key execd-shared.token; do
    [[ $(wc -c < "$secrets/$name") -eq 64 ]] || { echo "$name 长度异常，请检查凭据" >&2; exit 1; }
done

# 拒绝与旧版写入者共用数据卷，避免双写。
running=$(docker compose ps --services --status running --orphans)
if grep -Eq '^(alice|bob|uploader)$' <<< "$running"; then
    echo '请先停用旧版执行容器和上传器' >&2
    exit 1
fi
case ${1:-} in
    '') build=--build ;;
    --no-build) build=--no-build ;;
    *) echo '用法 bash start.sh [--no-build]' >&2; exit 2 ;;
esac
docker compose up -d "$build" --wait --wait-timeout 75

# 容器启动后，网关仍需完成一次隔离会话自检。
url="http://127.0.0.1:${SHELLBERTH_PORT:-18772}"
for attempt in {1..30}; do
    if curl -fs --max-time 2 "$url/readyz" >/dev/null; then
        echo "ShellBerth 已就绪 $url"
        exit 0
    fi
    sleep 1
done
echo '网关未就绪，请检查 docker compose logs --tail 50 gateway executor storage' >&2
exit 1
