#!/usr/bin/env bash
set -euo pipefail
umask 077
trap 'echo "验收失败，位置 $LINENO" >&2; tail -n 8 /run/mount.log 2>/dev/null || true' ERR
source ./mounts.sh
gocryptfs -version
rclone version | sed -n 1p
mkdir -p /cipher /cache /run/probe
# 测试启动时提示空间不足，长驻部署应由宿主机监控卷可用空间。
if (( $(df -B1 --output=avail /cache | tail -1) < 5*1024**3 )); then
    echo '警告：缓存所在磁盘可用空间低于 5 GiB' >&2
fi
start_store source 9000
source_pid=$store_pid
# 单独运行租户权限验收，避免把 root 下读写正常误判为可以上线。
case ${1:-} in
    --permissions) source ./permissions.sh; exit 0 ;;
    '') ;;
    *) echo '用法 bash tests/storage/run.sh [--permissions]' >&2; exit 2 ;;
esac
mount_store source
new_user alice
new_user bob

# 用独立 Shell 模拟连续工具请求，两个用户写同一个相对路径。
for user in alice bob; do
    bash -ec 'cd "/run/$1"; echo "marker-$1-123456" >private.txt' _ "$user"
    bash -ec 'test "$(cat "/run/$1/private.txt")" = "marker-$1-123456"' _ "$user"
done
echo 'PASS 两个独立解密目录，跨进程立即可读'
# 错误密钥必须明确被拒绝，避免把挂载错误误报成密码学测试成功。
if gocryptfs -passfile /run/bob.key /cipher/alice /run/probe >/run/wrong.log 2>&1; then
    echo '错误密钥意外解锁' >&2
    exit 1
fi
grep -Eiq 'password incorrect|incorrect password|wrong password' /run/wrong.log
echo 'PASS 错误密钥被拒绝'

# 文件常见操作和跨块随机写。保存原文摘要，用于冷启动后的逐字节校验。
cd /run/alice
mkdir docs
head -c 65536 /dev/urandom >tmp
printf patched | dd of=tmp seek=4094 bs=1 conv=notrunc status=none
mv tmp docs/result
touch obsolete
rm obsolete
sha256sum docs/result > /run/expected
cd /test
lock_users
wait_upload
echo 'PASS 后台上传，远端与本地密文一致'

# 确认修改仍在回写队列中时模拟 rclone 崩溃，保留相同缓存目录重启。
unlock alice
echo 'marker-pending-123456' >>/run/alice/private.txt
lock_user alice
if rclone check --download /cipher source:workspaces >/run/pending.log 2>&1; then
    echo '未捕获待回写窗口' >&2
    exit 1
fi
grep -Eiq 'alice/.*sizes differ' /run/pending.log
echo 'PASS 已确认远端仍是旧版本，开始模拟进程中断'
kill -KILL "$mount_pid"
wait "$mount_pid" 2>/dev/null || true
# FUSE 进程消失后 stat 可能返回 ENOTCONN，直接读内核挂载表判断残留挂载。
if grep -q ' /cipher ' /proc/self/mountinfo; then umount -l /cipher; fi
mount_store source
wait_upload
echo 'PASS rclone 崩溃后恢复上传'
umount /cipher
wait "$mount_pid" 2>/dev/null || true

# 仅复制密文对象和加密元数据。停止源站，使用空缓存验证目标站可独立解密。
start_store target 9100
rclone copy source:workspaces target:workspaces
rclone check --download source:workspaces target:workspaces
kill "$source_pid"
wait "$source_pid" || true
mount_store target
# 检查具体样本，不把扫描当作对宿主所有持久化介质的证明。
find /cipher /cache -type f > /run/paths
grep -q '^/cache/source/' /run/paths
if grep -F 'private.txt' /run/paths; then exit 1; fi
while IFS= read -r file; do
    if grep -aF 'marker-' "$file" >/dev/null; then exit 1; else test "$?" = 1; fi
done </run/paths
echo 'PASS 密文目录及缓存未发现样本文件名或内容'
unlock alice
unlock bob
grep -Fxq marker-alice-123456 /run/alice/private.txt
grep -Fxq marker-pending-123456 /run/alice/private.txt
test "$(cat /run/bob/private.txt)" = marker-bob-123456
test ! -e /run/alice/obsolete
test ! -e /run/alice/tmp
(cd /run/alice && sha256sum -c /run/expected)
lock_users
umount /cipher
echo 'PASS 独立 MinIO 目标站冷启动、原密钥解密和内容校验'
wait "$mount_pid" 2>/dev/null || true

# 用新的大文件区分已有小样本。缩短空闲期限和扫描间隔，使清理早于回写发生。
mount_store target 1s 1s
unlock alice
head -c 262144 /dev/urandom >/run/alice/cache-test
sha256sum /run/alice/cache-test >/run/cache-test.sha256
lock_user alice
cached=$(find /cache/target/vfs -type f -size +250k)
test -f "$cached"
sleep 3
test -f "$cached"
# 直接查目标桶，确认文件仍在等待回写，排除已上传但尚未淘汰的情况。
object="target:workspaces/alice/$(basename "$cached")"
rclone lsf target:workspaces/alice > /run/remote-files
if grep -Fxq "$(basename "$cached")" /run/remote-files; then
    echo '未捕获空闲清理早于回写的窗口' >&2
    exit 1
fi
echo 'PASS 空闲期限已过，待上传文件仍在缓存'
for _ in {1..30}; do
    if [[ ! -e "$cached" ]]; then break; fi
    sleep 1
done
test ! -e "$cached"
rclone lsjson --stat "$object" >/dev/null
unlock alice
sha256sum -c /run/cache-test.sha256
lock_user alice
umount /cipher
echo 'PASS 已上传的闲置文件自动淘汰，重新读取后摘要一致'
