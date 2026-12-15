ARG EXECD_VERSION=release-1.3.1
FROM opensandbox/execd:$EXECD_VERSION AS upstream
FROM golang:1.24.8-bookworm AS executor-build
# 只将运行所需文件放入 /out，避免将源码与构建配置带入最终镜像。
WORKDIR /src
COPY go.mod ./
COPY supervisor ./supervisor/
RUN CGO_ENABLED=0 go build -trimpath -o /out/supervisor ./supervisor
WORKDIR /out
COPY guard.c isolation.toml ./
COPY official/ ./official/
RUN cc -static -O2 -Wall -Wextra -Werror -o guard guard.c \
    && rm -f guard.c official/.gitkeep \
    && mkdir bin && ln -s ../supervisor bin/bwrap

FROM debian:bookworm-slim AS executor
RUN apt-get update \
    && apt-get install -y --no-install-recommends bash curl python3 util-linux \
    && rm -rf /var/lib/apt/lists/* \
    && mkdir -p /workspace /official

COPY --from=upstream /execd /opt/opensandbox/execd
COPY --from=upstream /usr/local/bin/bwrap /usr/local/bin/bwrap
COPY --from=upstream /opt/opensandbox/opensandbox-session-gate /opt/opensandbox/opensandbox-session-gate
COPY --from=upstream /opt/opensandbox/opensandbox-launcher /opt/opensandbox/opensandbox-launcher
COPY --from=executor-build /out/ /opt/shellberth/
# 直接使用 Execd 的配置入口。镜像只保存固定参数，令牌摘要在启动时生成。
ENV EXECD_INIT_AUTH=true EXECD_ISOLATION_CONFIG=/opt/shellberth/isolation.toml
ENV PATH=/opt/shellberth/bin:${PATH}
ENTRYPOINT ["/opt/shellberth/supervisor"]
