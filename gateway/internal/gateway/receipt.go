package gateway

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"shellberth/gateway/internal/execd"
)

// 锁代表网关仍持有这份工作区。网关故障时内核释放锁，Executor 自主收回任务。
// 所有控制文件均在 root 独占的租约目录中，用户只能看到单独绑定的工作区。
func lockLease(dir string) (*os.File, error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// 只有执行器确认会话已受资源约束后，才允许向会话发送业务数据。
// 声明的是请求预算，网关不创建资源组，也不向任何进程发送信号。
func admit(dir string, seconds int) error {
	ready, err := os.ReadFile(filepath.Join(dir, "ready"))
	if err != nil || string(ready) != "1" {
		return errors.New("缺少执行器资源确认")
	}
	path := filepath.Join(dir, "run")
	if err = os.WriteFile(path+".tmp", []byte(strconv.Itoa(seconds)), 0600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

// 删除逻辑会话与内核回收是两个独立事件。即使 Execd 返回 404，
// 仍需通过本次回执确认所有进程已退出。
func receipt(dir string) error {
	deadline := time.Now().Add(4 * time.Second)
	for {
		result, err := os.ReadFile(filepath.Join(dir, "result"))
		if os.IsNotExist(err) && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
			continue
		}
		if err != nil {
			return err
		}
		switch string(result) {
		case "ok":
			return nil
		case "timeout":
			return execd.ErrTimeout
		case "oom":
			return fault{422, "memory_exceeded", "任务组内存超限，文件修改可能已生效"}
		default:
			return errors.New("执行器未确认正常结束")
		}
	}
}
