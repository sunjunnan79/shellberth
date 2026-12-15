"""离线导入旧 WS1。本工具只存在于 migrate 镜像，不接受网络请求。"""
import base64
import fcntl
import hashlib
import io
import json
import os
from pathlib import Path
import re
import subprocess
import tarfile
import time

from cryptography.hazmat.primitives.ciphers.aead import AESGCM
from views import KEYS, ROOT, provision, unlocked

REGISTRY = Path("/registry")
REMOTE = os.environ["WORKSPACE_REMOTE"]
LIMIT = 16 * 1024 * 1024


def legacy(record):
    # 只信任本地版本头。绝不从远端列表猜测当前版本，空工作区也要有旧状态目录。
    user = record["id"]
    state = Path("/legacy") / user
    if not state.is_dir():
        raise ValueError("缺少旧状态目录")
    head = state / "head.json"
    if not head.exists() and not list(state.iterdir()):
        return None
    info = json.loads(head.read_bytes())
    version = info["version"]
    if version == 0 and not info["sha256"]:
        return None
    if not isinstance(version, int) or version <= 0:
        raise ValueError("旧版本头无效")
    name = f"{version:020d}.bin"
    source = state / "commits" / name
    if not source.exists():
        source = Path("/cipher/users") / user / name
    with source.open("rb") as stream:
        data = stream.read(LIMIT + 16385)
    if len(data) > LIMIT + 16384 or data[:4] != b"WS1\0" or hashlib.sha256(data).hexdigest() != info["sha256"]:
        raise ValueError("旧密文验证失败")
    # 旧数据密钥与归档分别使用随机 12 字节 nonce，关联数据同时绑定账户与版本。
    aad = f"sandbox/workspace/v1:{user}:{version:020d}".encode()
    end = 8 + int.from_bytes(data[4:8], "big")
    kek = base64.b64decode(record["workspace_key"], validate=True)
    dek = AESGCM(kek).decrypt(data[8:20], data[20:end], aad)
    return AESGCM(dek).decrypt(data[end:end+12], data[end+12:], aad)


def unpack(data, root):
    # 不使用 extractall，拒绝绝对路径、链接及设备。新工作区使用统一权限。
    if data is None:
        return
    with tarfile.open(fileobj=io.BytesIO(data), mode="r:") as archive:
        for i, item in enumerate(archive):
            name = Path(item.name)
            if i >= 4096 or name.is_absolute() or ".." in name.parts or not name.parts:
                raise ValueError("非法归档条目")
            dest = Path(root) / name
            if item.isdir():
                dest.mkdir()
            elif item.isreg() and 0 <= item.size <= LIMIT and not item.issparse():
                payload = archive.extractfile(item).read()
                with dest.open("xb") as target:
                    target.write(payload)
                if dest.read_bytes() != payload:
                    raise ValueError("迁移后内容不一致")
            else:
                raise ValueError("不支持的归档类型")


def sync(path):
    fd = os.open(path, os.O_RDONLY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def migrate(path):
    raw = path.read_bytes()
    record = json.loads(raw)
    user, uid = record["id"], record["uid"]
    if not re.fullmatch("[a-z][a-z0-9_]{0,30}", user) or path.stem != user or not 10000 <= uid <= 60000:
        raise ValueError("旧账户身份无效")
    if "workspace_key" not in record and re.fullmatch("[0-9a-f]{32}", record["workspace_id"]):
        return
    data = legacy(record)
    handle = provision(uid)
    with unlocked(handle, uid) as root:
        unpack(data, root)
    # 通过独立的 rclone 客户端校验远端，成功前保留原注册记录。
    for _ in range(30):
        if subprocess.run(["rclone", "check", "--download", ROOT / handle,
                           f"{REMOTE}/v2/{handle}"], stderr=subprocess.DEVNULL, timeout=30).returncode == 0:
            break
        time.sleep(1)
    else:
        raise RuntimeError("远端密文未确认，旧登记记录保持原样")
    backup = KEYS / f"legacy-{handle}.json"
    backup.write_bytes(raw)
    del record["workspace_key"]
    record["workspace_id"] = handle
    tmp = REGISTRY / f".import-{handle}"
    tmp.write_text(json.dumps(record))
    # 仅同步迁移涉及的文件和目录，避免触发全宿主机的写回。
    for entry in (backup, KEYS, tmp):
        sync(entry)
    tmp.replace(path)
    sync(REGISTRY)
    print("迁移完成", user)


if __name__ == "__main__":
    with (REGISTRY / ".writer.lock").open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        ROOT.mkdir(exist_ok=True)
        for entry in REGISTRY.glob("*.json"):
            migrate(entry)
