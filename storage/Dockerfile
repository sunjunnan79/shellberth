FROM rclone/rclone:1.76.1 AS client
FROM debian:bookworm-slim AS base
RUN apt-get update && apt-get install -y --no-install-recommends \
    gocryptfs fuse3 ca-certificates curl util-linux && rm -rf /var/lib/apt/lists/*
RUN apt-get update && apt-get install -y --no-install-recommends python3 && rm -rf /var/lib/apt/lists/*
COPY --from=client /usr/local/bin/rclone /usr/local/bin/rclone
WORKDIR /app
COPY volume.sh server.py views.py ./
RUN mkdir /cipher
ENTRYPOINT ["/bin/sh","/app/volume.sh"]

# 离线迁移工具单独构建，日常镜像不包含旧快照解密代码。
FROM base AS migrate
RUN apt-get update && apt-get install -y --no-install-recommends python3-cryptography && rm -rf /var/lib/apt/lists/*
CMD ["migrate"]

FROM base AS storage
