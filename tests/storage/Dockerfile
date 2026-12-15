FROM shellberth-minio:latest AS store
FROM rclone/rclone:1.76.1 AS client
FROM debian:bookworm-slim
# 把测试组件放在同一个临时容器，避免依赖宿主机的挂载传播。
RUN apt-get update && apt-get install -y --no-install-recommends \
    gocryptfs fuse3 ca-certificates curl util-linux && rm -rf /var/lib/apt/lists/*
COPY --from=store /usr/local/bin/minio /usr/local/bin/minio
COPY --from=client /usr/local/bin/rclone /usr/local/bin/rclone
WORKDIR /test
COPY *.sh ./
ENTRYPOINT ["bash", "verify.sh"]
