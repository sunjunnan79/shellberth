# 仅在无业务卷的临时容器内测试最有利的单租户配置。
# 底层密文卷统一挂载，上层视图单独映射租户身份。
rclone mount source:workspaces /cipher --cache-dir /cache/source --vfs-cache-mode full \
    --allow-other --file-perms 0600 --dir-perms 0700 --daemon
mountpoint -q /cipher
mkdir /cipher/alice /run/alice
cat /proc/sys/kernel/random/uuid >/run/alice.key
gocryptfs -q -init -passfile /run/alice.key /cipher/alice >/dev/null
gocryptfs -fg -allow_other -force_owner 10000:10000 -passfile /run/alice.key /cipher/alice /run/alice &
crypt_pid[alice]=$!
for _ in {1..60}; do
    mountpoint -q /run/alice && break
    sleep .1
done
mountpoint -q /run/alice
# 不接受普通目录兜底，也不以 chmod 的返回值代替访问权限检查。
setpriv --reuid=10000 --regid=10000 --clear-groups bash -ec '
    cd /run/alice
    test "$(stat -c %u:%g:%a .)" = 10000:10000:700
    echo private >private
    test "$(cat private)" = private
    test "$(stat -c %u:%g:%a private)" = 10000:10000:600
    mkdir nested
    # 2.3 的 mkdir 返回值可能短暂缓存底层属主。即时检查可写性，再冷挂载核对属主。
    echo nested >nested/data
    test "$(cat nested/data)" = nested
'
# 在同一个解密视图上验证不同 UID 无权直接读取。
if setpriv --reuid=10001 --regid=10001 --clear-groups cat /run/alice/private >/dev/null 2>&1; then
    echo '其他 UID 意外读到内容' >&2
    exit 1
fi
lock_user alice
gocryptfs -fg -allow_other -force_owner 10000:10000 -passfile /run/alice.key /cipher/alice /run/alice &
crypt_pid[alice]=$!
for _ in {1..60}; do
    mountpoint -q /run/alice && break
    sleep .1
done
mountpoint -q /run/alice
setpriv --reuid=10000 --regid=10000 --clear-groups bash -ec '
    cd /run/alice
    test "$(stat -c %u:%g:%a nested)" = 10000:10000:700
    test "$(cat nested/data)" = nested
'
lock_user alice
umount /cipher
echo 'PASS 租户 UID 读写和权限限制'
