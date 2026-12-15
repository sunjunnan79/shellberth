FROM shellberth-test-executor:local
# 仅复制测试客户端，沿用正式镜像的 Supervisor 和原版 Execd。
COPY session.py test.py /tests/
# 资源测试不挂存储，内存目录白名单仅限测试镜像。
RUN sed -i 's|"/views"|"/run/workspace-shared"|' /opt/shellberth/isolation.toml
