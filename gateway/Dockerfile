FROM golang:1.24.8-bookworm AS build
WORKDIR /src
COPY go.mod ./
COPY *.go ./
COPY internal/ ./internal/
RUN CGO_ENABLED=0 go build -trimpath -o /out/gateway .

# 网关只通过控制套接字申请工作区，不包含存储客户端或挂载助手。
FROM debian:bookworm-slim AS gateway
COPY --from=build /out/gateway /usr/local/bin/gateway
ENTRYPOINT ["/usr/local/bin/gateway"]
