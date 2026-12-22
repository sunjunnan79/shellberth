# ShellBerth

**One runtime. Private workspaces. Stateless shells.**

ShellBerth 是面向 AI Agent 的轻量级多租户沙箱。它基于 [OpenSandbox](https://github.com/opensandbox-group/OpenSandbox)，通过 HTTP JSON 提供 `bash`、`file/read` 和 `file/write` 三个工具。

多个用户共用一个常驻执行器。每次调用都从全新的 Shell 开始，文件保留在各自的加密工作区中，由 rclone 异步写入 S3 兼容对象存储。

[架构](#架构) · [快速开始](#快速开始) · [设计取舍](#设计取舍) · [请求生命周期](#请求生命周期) · [安全边界](#安全边界) · [并发与性能](#并发与性能) · [运维](#运维) · [OpenAPI 3](openapi.yaml)

> **适用范围**　单机部署、受控内测。执行器和用户进程共享宿主内核。当前版本不适合直接向公网开放任意代码执行。

## 架构

ShellBerth 的默认部署包含四个容器。Agent 只访问 Gateway，默认地址为 `127.0.0.1:18772`。执行器负责运行命令，Storage 负责提供当前用户的工作区，MinIO 保存密文。

```mermaid
flowchart TB
    agent[Agent] -->|HTTP JSON| gateway[Gateway]
    gateway -->|创建会话和执行工具| execd
    gateway -->|开户和申请工作区| manager
    subgraph executor[Executor · OpenSandbox]
        execd[官方 Execd] --> session[Bubblewrap 隔离会话]
        supervisor[Supervisor · cgroup v2] -->|限额与回收| session
        session --> guard[Guard] --> bash[Bash]
    end
    subgraph disk[Storage]
        manager[工作区管理] -->|按用户解锁| crypt[gocryptfs]
        crypt -->|密文读写| rclone[rclone · 单次挂载]
        rclone --- cache[(本地密文缓存)]
    end
    crypt -->|挂载到 /workspace| session
    rclone <-->|按需读取和后台回写| bucket[(MinIO)]
```

### 每个组件解决什么问题

| 组件 | 要解决的问题 | 实现方式 |
| --- | --- | --- |
| Gateway | 谁可以调用工具，如何避免单个用户占满执行器？ | 验证令牌，按身份选择工作区，限制并发和 Bash 调用频率，将三个工具封装为会话请求。 |
| Executor · OpenSandbox Execd | 怎样低成本地切换用户，又不继承上次的 Shell 状态？ | 多个用户共用常驻执行器，每次调用创建独立会话，结束后销毁。 |
| Executor · Bubblewrap | 怎样隔开不同用户的进程、目录和网络？ | 为会话创建独立命名空间，绑定当前用户的工作区和只读共享资料。 |
| Executor · Guard | 如何确认用户命令在预期权限下运行？ | 启动 Bash 前检查权限、Seccomp 和网络接口，设置进程限制，用 Landlock 限制文件访问。 |
| Executor · Supervisor | 命令派生多个子进程后，如何统一限额和回收？ | 用 cgroup v2 对整个请求限制内存、CPU 和进程数，超时后终止整组任务并确认退出。 |
| Storage · 工作区管理 | 如何动态开户，并控制明文目录的可见时间？ | 为新用户生成独立密钥和目录。请求期间独占解锁，结束后卸载。 |
| Storage · gocryptfs | 如何让程序正常读写文件，同时让缓存和对象桶只保存密文？ | 使用对应用户的密钥透明加解密，向会话提供普通文件目录。 |
| Storage · rclone | 如何避免按用户重复挂载桶，或让每次写入都等待远端上传？ | 持续挂载一个桶，使用本地密文缓存，按需读取并在后台回写。 |
| MinIO | 会话销毁后，文件保存在哪里？ | 提供 S3 兼容对象存储，持久保存已上传的加密文件和目录元数据。 |

### 工作区如何交给会话

网关通过私有 Unix 套接字联系 Storage。调用 `POST /v1/users` 时，Storage 在本地密钥卷生成用户密钥，在已挂载的桶内初始化加密目录。新增用户无需修改配置、重启服务或重新挂载桶。

每次调用工具时，Storage 临时解锁该用户的目录，这段独占使用期称为**租约**。Storage 通过 `rshared` 发布挂载，Executor 通过 `rslave` 接收。OpenSandbox 将本次租约的 `/views/lease-…` 绑定到会话内的 `/workspace`。挂载事件单向传播，文件仍可读写。宿主机 root、Storage 和 Executor 管理进程可以看到所有活跃的解密目录，网关没有这个挂载。

**用户在会话中看到什么？**

| 路径 | 权限 | 下次调用时 |
| --- | --- | --- |
| `/workspace` | 当前用户读写，Bash 默认工作目录 | 重新解锁同一用户目录 |
| `/tmp` | 本次会话私有，兼作 `HOME` | 重新创建 |
| `/official` | 所有用户共享只读 | 来自执行器镜像，默认空目录 |

例如，第一次请求执行 `export NAME=demo; echo "$NAME" > /workspace/name.txt`。下一次请求中 `NAME` 已经消失，`cat /workspace/name.txt` 仍会输出 `demo`。

## 快速开始

在原生 Linux Docker Engine 所在主机上运行。Docker Desktop 不支持这里需要的挂载传播。主机需支持 FUSE、私有 cgroup v2 命名空间和子树委派、cgroup.kill、Landlock，并安装 Docker Compose v2、Bash、OpenSSL 和 curl。下面的示例和验收脚本用 Python 3 标准库解析 JSON。

首次部署和每次宿主机重启后，先准备独立挂载点。以下命令仅用于新建的专用空目录，不能复用业务目录。多套部署需各自设置独立的 `SHELLBERTH_VIEWS_ROOT`。

~~~bash
sudo mkdir -m 0700 /run/shellberth-views
sudo mount -t tmpfs -o mode=0700,nosuid,nodev,size=4m tmpfs /run/shellberth-views
sudo mount --make-rshared /run/shellberth-views
~~~

在仓库根目录运行以下命令，看到 `ShellBerth 已就绪` 后即可开户。首次启动生成服务密钥并构建镜像，以后可用 `bash start.sh --no-build` 复用镜像。

```bash
bash start.sh
docker compose ps
```

### 可选配置

在运行 `bash start.sh` 前用 `export` 设置以下环境变量。后续示例请在同一终端执行。

| 环境变量 | 默认值 | 用途 |
| --- | --- | --- |
| `SHELLBERTH_PORT` | `18772` | 本机 HTTP 端口 |
| `SHELLBERTH_VIEWS_ROOT` | `/run/shellberth-views` | 宿主机专用共享挂载点，需按上面的步骤准备 |
| `SHELLBERTH_GLOBAL_CONCURRENCY` | `2` | 所有用户共享的工具并发上限 |
| `SHELLBERTH_BASH_PER_MINUTE` | `10` | 每用户每分钟补充的 Bash 调用次数 |
| `SHELLBERTH_BASH_BURST` | `3` | 每用户可累积的 Bash 调用次数 |

## 创建首个用户并调用工具

在同一 Bash 终端依次执行。新部署有 0 个业务用户，开户只需执行一次。返回的 `api_key` 保存在当前 Shell 的 `API_KEY` 变量中，请及时转存至密钥管理系统。

```bash
BASE="http://127.0.0.1:${SHELLBERTH_PORT:-18772}/v1"
API_KEY=$(curl -fsS "$BASE/users" \
  -H "X-Sandbox-Admin-Key: $(cat .local/secure/admin.key)" \
  -H 'Content-Type: application/json' \
  -d '{"user_id":"user_001"}' | python3 -c 'import json,sys; print(json.load(sys.stdin)["api_key"])')
```

用 API Key 换取 15 分钟有效的令牌，网关重启后重新换取。

```bash
TOKEN=$(curl -fsS -X POST "$BASE/auth/token" \
  -H "OPEN-SANDBOX-API-KEY: $API_KEY" \
  | python3 -c 'import json,sys; print(json.load(sys.stdin)["access_token"])')
```

写入一个文件，分别用 Bash 和文件工具读取，两个结果都应该包含 `hello`。接口定义见 [OpenAPI 3.0.3](openapi.yaml)。

```bash
curl -fsS "$BASE/tools/file/write" -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' -d '{"path":"hello.txt","content":"hello"}'

curl -fsS "$BASE/tools/bash" -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' -d '{"command":"cat hello.txt"}'

curl -fsS "$BASE/tools/file/read" -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' -d '{"path":"hello.txt"}'
```

管理员密钥只用于用户管理，请勿交给 Agent。若丢失用户密钥，使用相同的管理请求头和请求体调用 `POST /v1/users/rotate-key`。轮换会撤销旧令牌，保留工作区。

### 可选的直接联网模式

默认会话只有回环接口。仅在所有任务均可信时，使用 [Compose 联网配置](compose.online.yaml) 为执行器接入 Docker 出口网络，并让会话共享执行器网络。切换前先结束在途任务，在仓库根目录执行以下命令。

```bash
# 开启直接联网，当前终端的后续 Compose 命令也使用此配置
export COMPOSE_PATH_SEPARATOR='|'
export COMPOSE_FILE='compose.yaml|compose.online.yaml'
bash start.sh

# 恢复默认断网模式
export COMPOSE_FILE=compose.yaml
bash start.sh
```

要跨终端保留选择，可将 `COMPOSE_PATH_SEPARATOR` 和 `COMPOSE_FILE` 写入本地 `.env`，关闭时删除这两项并重建服务。不要单独设置网关的 `SHELLBERTH_SHARE_NET`，执行器还会检查由 Compose 挂入的只读标记。

**联网范围覆盖全部租户。** 会话能访问公网、执行器可达的内网地址和 Execd 控制端口，也能通过网络发送工作区数据。此模式没有域名白名单，不能用于不可信任务。

每次会话都会设置 `CCNU_KB_BASE_URL=https://ccnu-kb.muxixyz.com`。基础镜像可用 `curl -fsS "$CCNU_KB_BASE_URL/v1/healthz"` 测试联网。自行安装 [kbctl](https://github.com/muxi-Infra/ccnu-kb-CLI) 后也可以运行 `kbctl health`。

## 设计取舍

| 选择 | 解决的问题 | 代价 |
| --- | --- | --- |
| 常驻 Execd，按请求创建会话 | 切换用户无需启动容器，避免继承上次的环境变量和后台任务 | 每次仍需创建和销毁命名空间，共享执行器也扩大了故障影响范围 |
| 三个工具共用一个 Bash 入口 | 文件工具与用户命令使用相同的 UID、挂载和权限 | 读取小文件也需创建会话 |
| 同一用户串行执行 | 避免同一工作区文件竞态 | 同用户并发请求会收到 `429`，包括读请求 |
| 独立存储容器 | 隔离 OSS 凭证、每用户解锁密钥和挂载权限 | 每个活跃请求需要一个 gocryptfs 视图 |
| 文件级后台回写 | Bash 与文件接口可以立即互读 | 失败不回滚，回写前丢失缓存可能丢失修改 |

### 身份与密钥

| 凭据 | 谁持有 | 用途 |
| --- | --- | --- |
| 管理员密钥 | 管理后端 | `X-Sandbox-Admin-Key` 创建用户或轮换 API Key |
| 用户 API Key | 业务后端 | `OPEN-SANDBOX-API-KEY` 换取短期令牌，登记表只保存摘要 |
| Bearer 令牌 | Agent 调用端 | 调用工具，15 分钟有效，可用 `DELETE /v1/auth/token` 撤销 |
| 工作区解锁密钥 | Storage 的 `storage-keys` 卷 | 每账户独立随机生成，解锁对应的 gocryptfs 目录 |

网关仅记录 API Key 摘要、UID 和随机工作区编号。轮换 API Key 会撤销旧令牌，保留工作区编号和加密密钥，已开始的调用继续执行。

### 为什么文件工具也走 Bash

在本项目的 Execd 1.3.1 配置下，直接使用官方文件接口能跟随符号链接，也能读取租户无权读取的 `000` 文件。网关只用该接口传输私有 `/tmp` 中的固定文件，再由 [Bash 脚本](gateway/internal/gateway/file_script.go) 以租户身份执行读写。

路径逐级检查，拒绝符号链接。文件内容单独传输，写入时先生成同目录临时文件，再改名替换。这个设计依赖每次请求独占明文目录。若要允许同一工作区并行写入，需先重新设计路径检查和写入协调。

## 请求生命周期

1. 网关按认证身份取得 UID 与工作区编号。Storage 取得用户锁，按需解锁 `/cipher/v2/<编号>`。
2. Execd 创建隔离会话。启动入口核对传播目录的 FUSE 类型、属主和权限后，由 Bubblewrap 绑定到 `/workspace`。无法确认挂载和资源组时不下发用户代码。
3. 用户写入经 gocryptfs 加密，rclone 把密文缓存在独立卷，文件关闭且闲置 5 秒后开始回写。每次调用结束都会释放解密视图，底层桶保持挂载。Storage 异常退出时残留的失效挂载将在重启后清理。
4. 网关等待执行器回执及 Storage 释放确认。成功仅说明工具执行完成，未确认远端落盘。

**文件权限**　目录固定为 `0700`，文件固定为 `0600`，不保证 `chmod` 生效。脚本请用 `bash script.sh` 运行。gocryptfs 2.3 创建子目录时可能短暂显示底层属主，重新挂载后恢复租户 UID。发生超时、OOM 或异常退出时，已写入的文件可能保留。文件级加密无法防止密文被替换为历史版本。

### 客户端如何处理异常

- **HTTP 200**　Bash 调用还要检查 `exit_code` 和 `truncated`。即使命令以非零码退出，退出前的文件变更也可能保留。
- **HTTP 422**　若错误码为 "memory_exceeded"，本次任务触发了组内 OOM。减少并行进程数或单次数据量后重试。
- **HTTP 429**　并发或频率超限，按 `Retry-After` 等待。文件操作共享并发名额，不消耗 Bash 令牌。
- **HTTP 503**　检查响应中的 `code`。`workspace_unavailable` 表示工作区不可用或释放未确认。`cleanup_pending` 表示会话清理尚未确认。
- **超时或响应丢失**　接口没有幂等键。重试追加文件等操作前，先读取工作区确认结果，避免重复执行。

## 安全边界

[Compose](compose.yaml) 为执行器设置只读根文件系统、Seccomp 和禁止提权。Execd 使用 `strict`、`setpriv` 和独立挂载。默认 `share_net=false`，[Guard](executor/guard.c) 检查会话仅有回环接口。显式联网时跳过此项检查，两种模式都检查有效权限和 Seccomp，设置资源限制并安装 Landlock 文件访问规则。

**必须信任宿主机、网关、Storage 和共享 Execd。** 网关能授权租户访问，Storage 能解密文件，Execd 能接触活跃会话的明文。静态加密无法保护已被这些组件读取的明文。网关与执行器之间的控制请求使用明文 HTTP，管理端口没有发布到宿主机，请勿将无关服务接入 `control` 网络。

执行器需要 `SYS_ADMIN` 等能力。当前环境在 Docker 29.3.0 内置 Seccomp 下无法完成 Bubblewrap 的 `pivot_root`，因此保留[定制配置](executor/seccomp.json)。Storage 需要 FUSE 和挂载能力。网关没有 SYS_ADMIN、FUSE 设备、存储网络或密文卷。

### 默认限制

| 范围 | 默认值 |
| --- | --- |
| 网关并发 | 全局 2，每用户 1 |
| Bash 频率 | 每用户每分钟补充 10 次，允许突发 3 次 |
| Bash 调用 | 执行超时 1–30 秒，默认 30 秒。命令 32 KiB，合并输出 256 KiB |
| 文件工具 | 单次文件接口 1 MiB |
| 单次请求 | 整组内存 512 MiB、CPU 0.5 核、64 个进程或线程，禁用 swap |
| 会话内进程 | 每进程虚拟地址空间 1 GiB，供 Go 运行时预留映射。文件描述符 256，单文件 16 MiB。每 UID 最多 64 个进程或线程 |
| 共享执行器 | 2 核、2 GiB 内存、256 个进程或线程 |

### 谁负责回收任务

[Supervisor](executor/supervisor/main.go) 在执行器容器内启动原版 Execd。同一二进制兼作 [Bubblewrap 启动入口](executor/supervisor/launch.go)，通过执行器内部的 Unix 套接字申请资源组，归组后原地执行原版 Bubblewrap。会话看不到管理套接字和资源控制目录。网关不操作 PID 或 cgroup。

- **正常结束**　网关持有本次工作目录的锁。执行器在用户代码运行前确认归组，结束后清理残留进程，等内核报告 `populated=0` 并移除资源组，再通过租约目录发布[回执](gateway/internal/gateway/receipt.go)。
- **超时**　[监督进程](executor/supervisor/watch.go) 在组外计时。会话准备阶段最多等待 12 秒，收到执行预算后独立计时，包含工具脚本及数据传输。Bash 最长 30 秒，文件工具 10 秒。检查间隔为 10 毫秒，实际退出确认还需要调度和回收时间。整个 HTTP 请求另含解锁、会话创建和清理耗时。
- **网关故障**　内核释放租约锁，执行器独立终止任务。网关重启后清理遗留的会话与租约目录。若 Execd 异常退出，Supervisor 回收任务后退出，Docker 按 `on-failure` 重启执行器。
- **部署条件**　私有 cgroup 挂载、控制器或整组终止能力不可用时，执行器拒绝启动。资源限制始终开启，不需要开关。无需挂载宿主机 cgroup 树或 Docker 套接字。使用 `bash start.sh` 同步重建网关和执行器。

每组配额包含 Bubblewrap 和 Shell 的开销，不包含 Storage 解锁目录和回写时的内存。启动入口依赖 Execd 查找 bwrap 的方式和挂载参数格式，更换 Execd 版本后需重新验收。

### 独立资源验收

运行 `bash tests/cgroup/run.sh`，在断网的临时容器里用正式 Supervisor 和原版 Execd [验证](tests/cgroup/test.py) CPU 节流、进程数、组内 OOM、并发会话存活及超时清理。测试客户端将 Execd 自身超时设为 36 秒，单独观察 Supervisor 的 30 秒期限。该脚本不连接业务网关或 MinIO。

## 并发与性能

默认部署允许 **2 个工具调用同时执行，每个用户最多 1 个**。不同用户可以并行创建会话。Bubblewrap 在创建时需要绑定目录，因此网关用[读写锁](gateway/internal/gateway/shared.go)让删除会话和卸载工作区避开创建阶段。命令运行期间不持有这把锁。Storage 的 Unix 套接字最多排队等待接收 128 个连接，工具并发仍由网关控制。

### 短任务压测

100 个用户轮流发起请求，每轮 60 次 Bash 输出短文本、25 次读文件、15 次写文件，文件大小为 4 KiB。每档运行三轮，校验命令输出、读取内容和写入字节数。下表按总成功数和总耗时计算吞吐量，延迟取三轮合并后的端到端分位数。

| 并发客户端 | 成功请求 | 有效 QPS | P50 | P95 | P99 |
| ---: | ---: | ---: | ---: | ---: | ---: |
| 8 | 300/300 | 23.95 | 320 ms | 402 ms | 477 ms |
| 12 | 300/300 | 18.05 | 664 ms | 948 ms | 1,055 ms |
| 16 | 300/300 | 17.96 | 923 ms | 1,405 ms | 1,484 ms |
| 24 | 300/300 | 14.39 | 1,801 ms | 2,250 ms | 2,659 ms |
| 32 | 300/300 | 14.09 | 2,530 ms | 3,414 ms | 3,740 ms |

独立复测中，8 并发的 100 次混合调用全部通过，有效吞吐为 18.39 QPS，P95 为 732 ms。短测结果存在波动，容量规划请预留余量。

本次测试在 Docker Desktop 的单个断网容器内用 Linux 挂载命名空间模拟组件间传播。服务、MinIO 和压测客户端共用 8 个逻辑核、12 GiB 内存，网关全局并发设为 32。测试使用预先写入的文件，响应时间不包含等待远端回写完成的时间。

**本轮 8 并发吞吐最高。** 继续增加并发后，更多时间花在等待清理上。相同规模的短任务可以从 8 并发开始验证。默认 Compose 的执行器只有 2 核、2 GiB 和 256 个进程或线程，调高 `SHELLBERTH_GLOBAL_CONCURRENCY` 前需一起核算这些限制。原生 Linux 多容器部署、长任务和远端对象存储需按实际负载复测。

## 运维

```bash
bash tests/verify.sh   # 仅用于测试环境，每次创建两个验收用户，清理文件后保留账户
docker compose logs --tail 50 gateway executor storage
docker compose down      # 停止服务并保留数据卷
```

- **缓存**　`cipher-cache` 保存密文。目标 10 GiB、预留 5 GiB、闲置 30 分钟清理，每 30 秒检查一次。打开和待上传的文件可能超出软限制。监控卷剩余空间，底层不支持 `fallocate`。没有独立用户总容量配额。
- **备份**　保留 `.local/secure/`、`user-registry`、`storage-keys`、`cipher-cache` 和完整对象桶，包括 gocryptfs 配置及目录向量。不要执行 `docker compose down -v`。备份前先停写并确认已回写。仅实测 MinIO，七牛 Kodo 仍需配置外部网络、独立 rclone 配置和区域端点。
- **共享资料**　放入 `executor/official/`，重新构建执行器。
- **验证**　`bash tests/storage/run.sh` 检查密钥、回写、重启补传、缓存淘汰及跨桶恢复。`bash tests/storage/run.sh --permissions` 检查固定权限和跨 UID 拒绝。

## 源码导航

[Gateway](gateway/) 和 [Executor](executor/) 各自包含独立的 Go 模块和 Dockerfile。[MinIO](minio/) 提供本地对象存储。[Storage](storage/) 管理密钥和挂载。根目录的 [Compose](compose.yaml) 组装四个服务，[tests](tests/) 存放跨服务验收脚本和执行器资源测试。

在 Linux 上从仓库根目录运行单元测试和静态检查。

~~~bash
(cd gateway && go test ./... && go vet ./...)
(cd executor && go test ./... && go vet ./...)
~~~

| 想了解 | 从这里开始 |
| --- | --- |
| 用户登记、API Key 轮换、令牌签发 | [directory.go](gateway/internal/gateway/directory.go) · [auth.go](gateway/internal/gateway/auth.go) |
| 进程监管与资源回收 | [main.go](executor/supervisor/main.go) · [cgroup.go](executor/supervisor/cgroup.go) · [watch.go](executor/supervisor/watch.go) |
| 请求调度与会话调用 | [server.go](gateway/internal/gateway/server.go) · [client.go](gateway/internal/execd/client.go) |
| 存储授权与挂载交接 | [storage.go](gateway/internal/gateway/storage.go) · [server.py](storage/server.py) · [view.go](executor/supervisor/view.go) |
| 解密视图与缓存 | [views.py](storage/views.py) · [volume.sh](storage/volume.sh) |
