#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../.."
# 复用项目的 MinIO 构建，已有镜像时不覆盖它。
docker image inspect shellberth-minio:latest >/dev/null 2>&1 ||
    docker build -t shellberth-minio:latest minio
image=$(docker build -q tests/storage)
# 使用独立匿名缓存卷，保留至测试容器退出，由 --rm 回收。
# 只有容器内回环网络，无宿主目录、业务卷、端口或真实密钥。
docker run --rm --init --network none --device /dev/fuse --cap-add SYS_ADMIN \
    --volume /cache --tmpfs /run:mode=0755,nosuid,nodev --memory 2g --memory-swap 2g "$image" "$@"
