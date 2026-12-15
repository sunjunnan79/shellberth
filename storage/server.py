"""控制连接代表租约，断开后撤销本次解密挂载。"""
import os
from pathlib import Path
import re
import socketserver
import sys
import subprocess
import shutil
from views import ROOT, provision, unlocked, clean_views

CONTROL = Path("/control/storage.sock")


class Handler(socketserver.StreamRequestHandler):
    timeout = 75

    def handle(self):
        try:
            line = self.rfile.readline(128).decode("ascii").strip()
            if line == "ping":
                self.wfile.write(b"+")
                return
            match = re.fullmatch(r"([1-6][0-9]{4}) (new|(?:[0-9a-f]{32}|probe) lease-[0-9]{1,12})", line)
            if not match or int(match[1]) > 60000:
                raise ValueError("身份或租约格式不正确")
            uid = int(match[1])
            if match[2] == "new":
                self.wfile.write(provision(uid).encode())
                return
            handle, lease = match[2].split()
            # 只确认挂载就绪。内核负责将它传播到执行器，控制连接关闭即撤销视图。
            with unlocked(handle, uid, lease):
                self.wfile.write(b"+")
                if self.rfile.read(1) != b"-":
                    return
            # 关闭视图并释放用户独占锁以后才确认，避免紧邻的下一次调用抢锁。
            self.wfile.write(b"+")
        except Exception as exc:
            print("工作区请求失败", exc, file=sys.stderr)


class Server(socketserver.ThreadingUnixStreamServer):
    # 突发开户和挂载会同时连接本地套接字。扩大等待 accept 的队列，
    # 避免默认的 5 个槽位过早耗尽。工具并发上限仍由 Gateway 控制。
    request_queue_size = 128
    daemon_threads = True

    def service_actions(self):
        # 底层 rclone 异常退出时由 Compose 重启恢复持久缓存。
        if subprocess.run(["mountpoint", "-q", "/cipher"]).returncode:
            os._exit(1)


if __name__ == "__main__":
    # 单实例独占密钥卷和监听目录。套接字目录不与业务账户卷共用。
    os.umask(0o077)
    if shutil.disk_usage("/var/cache/workspace").free < (5 << 30):
        print("警告：缓存卷可用空间低于 5 GiB", file=sys.stderr)
    ROOT.mkdir(exist_ok=True)
    CONTROL.unlink(missing_ok=True)
    clean_views()
    with Server(str(CONTROL), Handler) as server:
        server.serve_forever(poll_interval=3)
