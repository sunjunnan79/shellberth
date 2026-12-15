# 只使用容器内的随机凭据。每个 MinIO 实例有独立的数据目录和端口。
export MINIO_ROOT_USER=localtest MINIO_ROOT_PASSWORD=$(cat /proc/sys/kernel/random/uuid)
export MINIO_BROWSER=off RCLONE_CONFIG=/run/rclone.conf
start_store() {
    local name=$1 port=$2
    mkdir "/$name"
    minio server --address "127.0.0.1:$port" "/$name" >"/run/$name.log" 2>&1 &
    store_pid=$!
    for _ in {1..60}; do
        curl -fs "http://127.0.0.1:$port/minio/health/ready" >/dev/null && break
        sleep .25
    done
    cat >>"$RCLONE_CONFIG" <<EOF
[$name]
type = s3
provider = Minio
endpoint = http://127.0.0.1:$port
access_key_id = $MINIO_ROOT_USER
secret_access_key = $MINIO_ROOT_PASSWORD
force_path_style = true
EOF
    rclone mkdir "$name:workspaces"
}

# 让所有用户共用同一层 VFS 缓存，切换到迁移目标时使用全新的缓存目录。
mount_store() {
    # 仅最后的淘汰测试缩短时间。容量和剩余空间是清理目标，不能替代磁盘配额。
    local name=$1 max_age=${2:-30m} poll=${3:-30s}
    rclone mount "$name:workspaces" /cipher --cache-dir "/cache/$name" \
        --vfs-cache-mode full --vfs-write-back 5s --dir-cache-time 1m \
        --vfs-cache-max-size 10G --vfs-cache-min-free-space 5G \
        --vfs-cache-max-age "$max_age" --vfs-cache-poll-interval "$poll" \
        --log-level INFO --log-file /run/mount.log &
    mount_pid=$!
    for _ in {1..60}; do
        mountpoint -q /cipher && return 0
        sleep .2
    done
    tail /run/mount.log >&2
    return 1
}

# 密钥只保存在 tmpfs。初始化只在首次创建用户时执行，重新解锁不重新生成密钥。
declare -A crypt_pid
unlock() {
    gocryptfs -fg -q -passfile "/run/$1.key" "/cipher/$1" "/run/$1" &
    local pid=$!
    crypt_pid[$1]=$pid
    for _ in {1..60}; do
        mountpoint -q "/run/$1" && return 0
        kill -0 "$pid" || return 1
        sleep .1
    done
    return 1
}
new_user() {
    mkdir "/cipher/$1" "/run/$1"
    cat /proc/sys/kernel/random/uuid >"/run/$1.key"
    gocryptfs -q -init -passfile "/run/$1.key" "/cipher/$1" >/dev/null
    unlock "$1"
}
# umount 返回时加密进程可能仍持有底层文件描述符，等它退出后才能卸载底层。
lock_user() {
    umount "/run/$1"
    wait "${crypt_pid[$1]}"
}
lock_users() {
    lock_user alice
    lock_user bob
}

# 从独立客户端比较远端对象内容，避免只看到挂载点的本地缓存。
wait_upload() {
    for _ in {1..30}; do
        if rclone check --download /cipher source:workspaces > /run/check.log 2>&1; then
            return 0
        fi
        sleep 1
    done
    cat /run/check.log >&2
    tail /run/mount.log >&2
    return 1
}
