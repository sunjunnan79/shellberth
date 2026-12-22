/* 在会话 UID 下安装文件访问规则，然后原地执行 Bash 或文件工具。 */
#define _GNU_SOURCE
#include <errno.h>
#include <fcntl.h>
#include <linux/landlock.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/prctl.h>
#include <sys/resource.h>
#include <sys/syscall.h>
#include <unistd.h>

/* 有些构建镜像的 UAPI 头早于 ABI 3，位号在 Linux UAPI 中固定。 */
#ifndef LANDLOCK_ACCESS_FS_REFER
#define LANDLOCK_ACCESS_FS_REFER (1ULL << 13)
#endif
#ifndef LANDLOCK_ACCESS_FS_TRUNCATE
#define LANDLOCK_ACCESS_FS_TRUNCATE (1ULL << 14)
#endif

static const uint64_t readable = LANDLOCK_ACCESS_FS_READ_FILE | LANDLOCK_ACCESS_FS_READ_DIR;
static const uint64_t writable = LANDLOCK_ACCESS_FS_WRITE_FILE |
    LANDLOCK_ACCESS_FS_REMOVE_DIR | LANDLOCK_ACCESS_FS_REMOVE_FILE |
    LANDLOCK_ACCESS_FS_MAKE_DIR | LANDLOCK_ACCESS_FS_MAKE_REG |
    LANDLOCK_ACCESS_FS_MAKE_SOCK | LANDLOCK_ACCESS_FS_MAKE_FIFO |
    LANDLOCK_ACCESS_FS_MAKE_SYM;

static int reject(const char *step) {
    perror(step);
    return 125;
}

static int allow(int ruleset, const char *path, uint64_t access) {
    struct landlock_path_beneath_attr rule = { .allowed_access = access };
    rule.parent_fd = open(path, O_PATH | O_CLOEXEC);
    if (rule.parent_fd == -1)
        return -1;
    int result = (int)syscall(SYS_landlock_add_rule, ruleset, LANDLOCK_RULE_PATH_BENEATH, &rule, 0);
    int saved = errno;
    close(rule.parent_fd);
    errno = saved;
    return result;
}

/* 直接核对即将 exec 的进程，避免启动独立检查进程后丢失检查结果。
 * /proc 字段不可读或缺失时保留拒绝值。过滤器数量只能确认叠加，不能证明规则内容。 */
static int isolated(void) {
    FILE *status = fopen("/proc/self/status", "r");
    if (!status)
        return 0;
    unsigned long long caps = ~0ULL;
    int mode = -1, filters = -1;
    char *line = NULL;
    size_t size = 0;
    while (getline(&line, &size, status) >= 0) {
        if (sscanf(line, "CapEff: %llx", &caps) == 1) continue;
        if (sscanf(line, "Seccomp: %d", &mode) == 1) continue;
        sscanf(line, "Seccomp_filters: %d", &filters);
    }
    int valid = feof(status) && !caps && mode == 2 && filters >= 2;
    free(line);
    fclose(status);
    return valid && geteuid() != 0 && prctl(PR_GET_NO_NEW_PRIVS, 0, 0, 0, 0) == 1;
}

/* 控制网络仅供 Execd 使用。跳过两行表头后必须恰好有一行 lo，
 * 读到额外接口、截断行或读取失败时均拒绝运行。 */
static int loopback_only(void) {
    FILE *net = fopen("/proc/net/dev", "r");
    if (!net)
        return 0;
    char *line = NULL;
    size_t size = 0;
    int valid = getline(&line, &size, net) > 0 && getline(&line, &size, net) > 0 &&
        getline(&line, &size, net) > 0 && !strncmp(line + strspn(line, " \t"), "lo:", 3) &&
        strchr(line, '\n') && fgetc(net) == EOF && feof(net);
    free(line);
    fclose(net);
    return valid;
}

/* 保留原 Bash ulimit 的软硬上限。setrlimit 的文件和地址空间单位都是字节。
 * NPROC 按真实 UID 计，CPU 和地址空间按进程计，不覆盖常驻 Execd。 */
static int limit_workload(void) {
    struct rlimit core;
    if (getrlimit(RLIMIT_CORE, &core) || core.rlim_cur || core.rlim_max)
        return 0;
    const struct { int resource; rlim_t value; } limits[] = {
        {RLIMIT_NPROC, 64}, {RLIMIT_NOFILE, 256}, {RLIMIT_FSIZE, 16 << 20},
        /* 64 位 Go 启动时会预留页索引的虚拟地址空间。给 kbctl 留足映射空间，
         * 整个请求的实际内存仍由 Supervisor 的 memory.max 限制在 512 MiB。 */
        {RLIMIT_CPU, 30}, {RLIMIT_AS, 1UL << 30},
    };
    for (size_t i = 0; i < sizeof(limits) / sizeof(limits[0]); ++i) {
        struct rlimit limit = {limits[i].value, limits[i].value};
        if (setrlimit(limits[i].resource, &limit))
            return 0;
    }
    return 1;
}

int main(int argc, char **argv) {
    /* 只有部署方能挂入只读开关。会话环境变量和用户命令不能改变启动策略。 */
    int online = access("/etc/shellberth-online", F_OK) == 0;
    if (argc < 2 || !isolated() || (!online && !loopback_only()) || !limit_workload()) {
        fputs("会话权限、网络或资源限制未满足，拒绝执行\n", stderr);
        return 125;
    }
    int abi = (int)syscall(SYS_landlock_create_ruleset, NULL, 0, LANDLOCK_CREATE_RULESET_VERSION);
    if (abi < 1)
        return reject("Landlock ABI");

    /* 老内核的规则集不能包含未知位。ABI 1 默认拒绝跨父目录 reparent，
     * ABI 2 可限定其来源和目标，ABI 3 起还可单独约束 truncate。 */
    uint64_t versioned = 0;
    if (abi >= 2)
        versioned |= LANDLOCK_ACCESS_FS_REFER;
    if (abi >= 3)
        versioned |= LANDLOCK_ACCESS_FS_TRUNCATE;
    struct landlock_ruleset_attr attr = {
        .handled_access_fs = readable | writable | LANDLOCK_ACCESS_FS_EXECUTE |
            LANDLOCK_ACCESS_FS_MAKE_CHAR | LANDLOCK_ACCESS_FS_MAKE_BLOCK | versioned,
    };
    int ruleset = (int)syscall(SYS_landlock_create_ruleset, &attr, sizeof(attr), 0);
    if (ruleset == -1)
        return reject("Landlock create ruleset");

    const uint64_t executable = readable | LANDLOCK_ACCESS_FS_EXECUTE;
    const uint64_t scratch = executable | writable | versioned;
    const uint64_t device_io = LANDLOCK_ACCESS_FS_READ_FILE | LANDLOCK_ACCESS_FS_WRITE_FILE;
    /* 文件权限按挂载目标授予，不向整个根文件系统授权。Debian 的
     * /bin、/sbin 和库目录由 usr-merge 指向 /usr；/proc 已经是私有 PID 视图。 */
    const struct rule {
        const char *path;
        uint64_t access;
    } paths[] = {
        {"/usr", executable}, {"/etc", readable}, {"/proc", readable},
        {"/workspace", scratch}, {"/tmp", scratch}, {"/official", executable},
        {"/dev", LANDLOCK_ACCESS_FS_READ_DIR}, {"/dev/null", device_io},
        {"/dev/zero", device_io}, {"/dev/random", device_io},
        {"/dev/urandom", device_io}, {"/dev/tty", device_io},
    };
    for (size_t i = 0; i < sizeof(paths) / sizeof(paths[0]); ++i) {
        if (allow(ruleset, paths[i].path, paths[i].access) == -1)
            return reject(paths[i].path);
    }
    if (syscall(SYS_landlock_restrict_self, ruleset, 0) == -1)
        return reject("Landlock restrict self");
    close(ruleset);
    /* Execd 禁止继承容器环境。只在受限会话中设置知识库的公开地址。 */
    if (setenv("CCNU_KB_BASE_URL", "https://ccnu-kb.muxixyz.com", 1))
        return reject("CCNU_KB_BASE_URL");
    /* 规则作用于当前进程及其后代，exec 后仍有效，用户进程无法撤销。 */
    execv(argv[1], &argv[1]);
    return reject("Landlock exec");
}
