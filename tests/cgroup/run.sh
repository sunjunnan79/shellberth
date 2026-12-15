#!/usr/bin/env bash
# 只构建本地试验镜像，与正式 Compose 项目、端口、密钥和数据卷完全独立。
set -euo pipefail
cd "$(dirname "$0")/../.."
docker build -q -t shellberth-test-executor:local ./executor
tar -C tests/cgroup -cf - Dockerfile session.py test.py |
    docker build -q -t shellberth-test-cgroup:local -

# 和执行器使用相同的资源总额和能力集。仅在容器私有 cgroup 命名空间中分组。
# /run 中的控制目录不会绑定给用户。禁止在这里传入主机 cgroup 或 Docker socket。
cid=$(docker run -d --rm --pull=never --init --network none --read-only --cgroupns=private \
    --cpus=2 --memory=2g --memory-swap=2g --pids-limit=256 --ulimit core=0 \
    --cap-drop ALL --cap-add SYS_ADMIN --cap-add NET_ADMIN --cap-add SETUID \
    --cap-add SETGID --cap-add DAC_OVERRIDE --cap-add CHOWN --cap-add FOWNER \
    --cap-add SYS_CHROOT --cap-add KILL --security-opt no-new-privileges=true \
    --security-opt seccomp=./executor/seccomp.json \
    --tmpfs /run:rw,nosuid,nodev,size=32m --tmpfs /tmp:rw,nosuid,nodev,size=32m \
    --tmpfs /var/lib/execd/isolation:rw,nosuid,nodev,size=128m,mode=0700 \
    --entrypoint /bin/bash shellberth-test-cgroup:local -ec '
        umask 077
        mkdir /run/execd-secret /run/workspace-shared
        python3 -c "import secrets,sys; sys.stdout.write(secrets.token_hex(32))" > /run/execd-secret/token
        exec /opt/shellberth/supervisor')
trap 'docker stop "$cid" >/dev/null 2>&1 || true' EXIT
for attempt in {1..30}; do
    if docker exec "$cid" curl -fs http://127.0.0.1:44772/ready >/dev/null; then
        docker exec "$cid" python3 -Bu /tests/test.py
        exit 0
    fi
    sleep 1
done
echo "测试执行器未就绪" >&2
exit 1
