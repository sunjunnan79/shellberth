"""固定测试负载。检查子组内存、CPU、进程数和整组回收。"""
import time
from shutil import which
from concurrent.futures import ThreadPoolExecutor
from session import require, stats, receipt, ROOT, session


def check_basic():
    with session(10001) as (group, run, work):
        result = run("set -e; test ! -e /run/jobs; test ! -e /run/supervisor.sock; test ! -w /sys/fs/cgroup; id -u > uid")
        require((work/"uid").exists() and (work/"uid").read_text().strip()=="10001", result)
        print("PASS uid=10001, control directory hidden", flush=True)


def check_kbctl():
    # 直接经过 Execd 和 Guard 启动 CLI，确保环境过滤后地址仍有效。
    # 帮助命令无需联网，也能覆盖 Go 运行时虚拟地址空间预留。
    with session(10007) as (group, run, work):
        result = run("""set -eu
test "$CCNU_KB_BASE_URL" = https://ccnu-kb.muxixyz.com
test "$(ulimit -Hv)" = 1048576
kbctl --help > help.txt
echo ok > started""")
        require((work/"started").exists() and "kbctl" in (work/"help.txt").read_text(), result)
        require((group/"memory.max").read_text().strip() == "536870912", "请求内存上限异常")
        print("PASS kbctl --help, CCNU_KB_BASE_URL, 1 GiB address space, 512 MiB cgroup")


def check_limits():
    # CPU 限额既要看到内核节流事件，也要测量实际占用的核数。
    with session(10002) as (g, run, work):
        before = stats(g, "cpu.stat")
        start = time.monotonic()
        run("timeout 3s bash -c 'while :; do :; done'; echo done > cpu")
        elapsed = time.monotonic() - start
        after = stats(g, "cpu.stat")
        cores = (after["usage_usec"] - before["usage_usec"]) / (elapsed * 1e6)
        require((work/"cpu").exists() and after["nr_throttled"] > before["nr_throttled"]
                and 0.30 < cores < 0.65, f"CPU 配额未验证 {cores}")
        print(f"PASS CPU={cores:.3f} cores, throttled={after['nr_throttled']}")

    # 使用有界的休眠子进程验证 PID 控制器。未触发限制时最多创建 70 个。
    with session(10003) as (g, run, work):
        run("""python3 - <<'PY'
import subprocess
children = []
try:
    for i in range(70):
        children.append(subprocess.Popen(["sleep","5"]))
except BlockingIOError:
    open("count","w").write(str(len(children)))
finally:
    for p in children:
        p.terminate()
    for p in children:
        p.wait()
PY""")
        hits = stats(g, "pids.events")["max"]
        require(hits > 0 and (work/"count").exists(), "未触发 pids.max")
        print(f"PASS pids.max=64, children={(work/'count').read_text()}, hits={hits}")


def check_memory():
    # 两个会话同时存活。每个 Python 分配量均低于单进程限制，合计超过组限额。
    with session(10004) as (other, ping, other_work):
        with session(10005, "oom") as (g, run, work):
            run("""for i in 1 2 3; do
    python3 -c 'import time; data = bytearray(200*1024*1024); time.sleep(4)' &
done
wait""")
            receipt(g, work, "oom")
            ping("echo alive > alive")
            require((other_work/"alive").exists(), "并发会话受影响")
            print("PASS memory.max=512MiB, group OOM, peer alive")


def check_timeout():
    # 仅被动等待。Execd 自身的 36 秒超时晚于资源组监督器的 30 秒期限。
    with session(10006, "timeout") as (g, run, work), ThreadPoolExecutor(1) as pool:
        start = time.monotonic()
        future = pool.submit(run, "sleep 45 & echo ready > started; wait", 36)
        while not (work/"started").exists():
            require(time.monotonic()-start < 3 and not future.done(), "未启动计时负载")
            time.sleep(.02)
        while g.exists():
            require(time.monotonic()-start < 31, "超时组未清空")
            time.sleep(.01)
        elapsed = time.monotonic() - start
        receipt(g, work, "timeout")
        require(29.5 < elapsed < 31, "监督计时异常")
        print(f"PASS timeout: group removed after {elapsed:.3f}s")


if __name__ == "__main__":
    check_basic()
    # 基础镜像不依赖 kbctl。选装后必须能在真实受限会话内启动。
    if which("kbctl"):
        check_kbctl()
    check_limits()
    check_memory()
    check_timeout()
    check_basic()
    require(not list(ROOT.glob("lease-*")), "存在残留资源组")
    print("PASS Execd still running, no remaining job groups")
