#!/bin/sh
set -eu
umask 077
# 同一持久缓存不能由两个挂载进程并发使用，迁移也必须先停止线上写入。
exec 9>/keys/.lock
flock -n 9 || { echo '存储卷正在使用中' >&2; exit 1; }
chmod 0700 /keys /control
# 共享根由宿主准备。未开启传播时直接失败，避免用户写入占位目录。
if [ "${1:-}" != migrate ]; then
    test "$(stat -c '%u:%g:%a' /views)" = 0:0:700
    # 不同部署即使使用独立密钥卷，也不能清理彼此正在使用的视图。
    exec 8</views
    flock -n 8 || { echo '共享挂载点已被其他存储实例占用' >&2; exit 1; }
    findmnt -n -o PROPAGATION -M /views | grep -qw shared || {
        echo '需要 Linux 共享挂载 /views' >&2
        exit 1
    }
fi
# 唯一的桶挂载只存在于存储容器。凭证不传给网关和执行器。
: "${WORKSPACE_REMOTE:?缺少存储桶}"
if [ -z "${RCLONE_CONFIG:-}" ]; then
    export RCLONE_CONFIG=/dev/null RCLONE_CONFIG_STORE_TYPE=s3 RCLONE_CONFIG_STORE_PROVIDER=Minio
    export RCLONE_CONFIG_STORE_ENDPOINT=http://minio:9000 RCLONE_CONFIG_STORE_FORCE_PATH_STYLE=true
    export RCLONE_CONFIG_STORE_ACCESS_KEY_ID="$MINIO_ROOT_USER"
    export RCLONE_CONFIG_STORE_SECRET_ACCESS_KEY="$MINIO_ROOT_PASSWORD"
    unset MINIO_ROOT_USER MINIO_ROOT_PASSWORD
    # 仅内置 MinIO 需要初始化桶，外部存储必须由部署方准备。
    rclone mkdir "$WORKSPACE_REMOTE" --retries 8 --retries-sleep 1s
fi
# gocryptfs 以请求者的文件系统身份操作底层，因此需要 allow-other。
# 此挂载仅在本容器内，容器中没有租户进程，禁止把 /cipher 导出。
rclone mount "$WORKSPACE_REMOTE" /cipher --daemon --daemon-timeout 30s \
    --allow-other --file-perms 0600 --dir-perms 0700 --umask 0077 \
    --vfs-cache-mode full --cache-dir /var/cache/workspace --vfs-write-back 5s \
    --vfs-cache-max-size 10G --vfs-cache-max-age 30m --vfs-cache-min-free-space 5G \
    --vfs-cache-poll-interval 30s --dir-cache-time 1m --log-level INFO
mountpoint -q /cipher
if [ "${1:-}" = migrate ]; then
    exec python3 -Bu /app/migrate.py
fi
# 只有 rclone 和离线迁移需要对象存储访问参数，正常控制进程不继承凭证。
exec env -i PATH="$PATH" python3 -Bu /app/server.py
