package main

import (
	"errors"
	"os"
	"strconv"
	"syscall"
)

// Gateway 只把预期 UID 写入受保护的租约目录。必须核对传播后的真实挂载，
// 禁止在挂载失效时让用户命令落到宿主机上的普通目录。
func checkView(name string) error {
	raw, err := os.ReadFile(shared + name + "/uid")
	if err != nil {
		return err
	}
	uid, err := strconv.Atoi(string(raw))
	if err != nil || uid < 10000 || uid > 60000 {
		return errors.New("无效租户身份")
	}
	return verifyMount("/views/"+name, uint32(uid))
}

func verifyMount(path string, uid uint32) error {
	var info syscall.Stat_t
	var fs syscall.Statfs_t
	const fuseMagic = 0x65735546
	if syscall.Lstat(path, &info) != nil || info.Mode != syscall.S_IFDIR|0700 || info.Uid != uid || info.Gid != uid ||
		syscall.Statfs(path, &fs) != nil || fs.Type != fuseMagic {
		return errors.New("未收到属于当前租户的 FUSE 工作区")
	}
	return nil
}
