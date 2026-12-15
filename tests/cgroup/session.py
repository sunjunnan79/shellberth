"""独立测试只模拟网关持有工作区、调用官方 API，禁止测试代码帮执行器清理进程。"""
import fcntl
import json
import os
import secrets
import shlex
import shutil
import time
import urllib.error
import urllib.request
from contextlib import contextmanager
from pathlib import Path

ROOT = Path("/run/jobs")
TOKEN = Path("/run/execd-secret/token").read_text()


def require(ok, message):
    if not ok:
        raise RuntimeError(message)


def stats(group, filename):
    return {key: int(value) for key, value in
            (line.split() for line in (group/filename).read_text().splitlines())}


def api(path, body=None, method=None):
    req = urllib.request.Request("http://127.0.0.1:44772/v1/isolated/" + path,
        json.dumps(body).encode() if body is not None else None,
        {"Content-Type": "application/json", "X-EXECD-ACCESS-TOKEN": TOKEN}, method=method)
    try:
        with urllib.request.urlopen(req, timeout=39) as r:
            return r.read().decode()
    except urllib.error.HTTPError as e:
        if method == "DELETE" and e.code == 404:
            return ""
        raise RuntimeError(e.read().decode()[:500]) from e


def receipt(group, work, expected):
    path = work.parent / "result"
    deadline = time.monotonic()+4
    while not path.exists():
        require(time.monotonic() < deadline, "执行器没有发布回收确认")
        time.sleep(.01)
    require(path.read_text() == expected and not group.exists(), "回收状态错误")


@contextmanager
def session(uid, expected="ok"):
    name = "lease-" + str(secrets.randbits(60))
    group = ROOT/name
    work = Path("/run/workspace-shared")/name/"plain"
    work.mkdir(parents=True, mode=0o700)
    os.chown(work, uid, uid)
    lock = os.open(work.parent, os.O_DIRECTORY)
    url = None
    try:
        fcntl.flock(lock, fcntl.LOCK_EX)
        cfg = dict(profile="strict", uid_mode="setpriv", uid=uid, gid=uid, share_net=False,
                   env_passthrough={"mode":"deny"}, workspace={"path":"/workspace","mode":"ro"},
                   binds=[dict(source=str(work), dest="/workspace"),
                          dict(source="/opt/shellberth/official", dest="/official", readonly=True)])
        url = "session/"+json.loads(api("session", cfg))["session_id"]
        require((work.parent/"ready").exists() and stats(group,"cgroup.events")["populated"], "未归组")
        # 网关只提交预算，实际定时器在独立的 Supervisor 内。
        (work.parent/"pending").write_text("30")
        (work.parent/"pending").rename(work.parent/"run")

        def run(code, seconds=30):
            cmd = "cd /workspace && HOME=/tmp /opt/shellberth/guard /bin/bash --noprofile --norc -c "
            return api(url+"/run", dict(code=cmd+shlex.quote(code),timeout_seconds=seconds))

        yield group, run, work
        api(url, method="DELETE")
        receipt(group, work, expected)
    finally:
        os.close(lock)
        shutil.rmtree(work.parent)
