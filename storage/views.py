"""仅在存储容器内管理密钥、解密视图及其生命周期。"""
import contextlib
import fcntl
import os
from pathlib import Path
import secrets
import subprocess
import tempfile

KEYS = Path("/keys")
ROOT = Path("/cipher/v2")
VIEWS = Path("/views")


def provision(uid):
    # 句柄随机且不携带密钥。绑定 UID，轮换业务凭证不会改变存储身份。
    handle = secrets.token_hex(16)
    key = KEYS / f"{handle}.{uid}"
    initialize(key, ROOT / handle)
    return handle


def initialize(key, cipher):
    # 开户和一次性探针使用相同的初始化方式。
    with key.open("x") as f:
        f.write(secrets.token_hex(32) + "\n")
        f.flush()
        os.fsync(f.fileno())
    fd = os.open(key.parent, os.O_DIRECTORY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)
    cipher.mkdir(mode=0o700)
    # 使用 256 位随机口令，通过文件传入，避免出现在进程参数和环境变量中。
    subprocess.run(["gocryptfs", "-q", "-init", "-scryptn", "14", "-passfile", key, cipher],
                   stdout=subprocess.DEVNULL, check=True, timeout=15)


@contextlib.contextmanager
def unlocked(handle, uid, lease=None):
    # 自检使用私有 tmpfs 上的一次性密钥和密文，验证与业务相同的 FUSE 传播路径。
    # 离线迁移省略 lease，解密目录只在本容器 /run 内存在。
    if handle == "probe":
        with tempfile.TemporaryDirectory(dir="/run") as tmp:
            key = Path(tmp) / "password"
            cipher = Path(tmp) / "cipher"
            initialize(key, cipher)
            # 本地探针的底层目录需要允许探针 UID 写入，父目录仍由 root 独占。
            os.chown(cipher, uid, uid)
            with mount_view(key, cipher, uid, lease) as path:
                yield path
        return
    # 已登记用户的密钥或加密元数据缺失时必须失败，禁止创建空目录覆盖原数据。
    key = KEYS / f"{handle}.{uid}"
    cipher = ROOT / handle
    with key.open() as lock:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        if not (cipher / "gocryptfs.diriv").is_file():
            raise RuntimeError("缺少加密目录初始化向量")
        with mount_view(key, cipher, uid, lease) as path:
            yield path


@contextlib.contextmanager
def mount_view(key, cipher, uid, lease):
    # mkdir 必须独占成功，绝不覆盖同名挂载。挂载下层始终为 root:0700。
    path = VIEWS / lease if lease else Path(tempfile.mkdtemp(dir="/run"))
    if lease:
        path.mkdir(mode=0o700)
    try:
        # 默认后台模式会等到 FUSE 就绪才返回。由容器 init 回收退出的子进程。
        subprocess.run(["gocryptfs", "-q", "-allow_other", "-force_owner", f"{uid}:{uid}",
                        "-passfile", key, cipher, path], check=True, timeout=15)
        st = path.stat()
        if not path.is_mount() or (st.st_uid, st.st_gid, st.st_mode & 0o777) != (uid, uid, 0o700):
            raise RuntimeError("工作区身份异常")
        yield path
    finally:
        detach(path)


def clean_views():
    # Storage 崩溃时共享挂载可能留在宿主。仅清理专用根下的旧租约，绝不递归删文件。
    for path in VIEWS.glob("lease-*"):
        # 断开的 FUSE 可能连 lstat 都会失败。detach 只查挂载表，rmdir 不跟随链接。
        if path.name[6:].isdigit():
            detach(path)


def detach(path):
    # 只移除空挂载点，绝不递归删除工作区。读取内核挂载表兼容断开的 FUSE。
    if any(row.split()[4] == str(path) for row in Path("/proc/self/mountinfo").read_text().splitlines()):
        subprocess.run(["umount", "-l", "--", path], check=True)
    path.rmdir()
