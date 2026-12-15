FROM golang:1.24.8-bookworm AS build
# MinIO 社区版使用固定源码版本，Compose 启动不依赖历史镜像仓库。
RUN CGO_ENABLED=0 go install github.com/minio/minio@RELEASE.2025-10-15T17-29-55Z

FROM debian:bookworm-slim
COPY --from=build /go/bin/minio /usr/local/bin/minio
ENTRYPOINT ["/usr/local/bin/minio"]
