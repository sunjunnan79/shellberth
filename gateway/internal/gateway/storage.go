package gateway

import (
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"time"
)

// 网关仅持有随机目录编号。授权套接字只在网关和 Storage 之间共享。
var validHandle = regexp.MustCompile("^[0-9a-f]{32}$")

func storageRequest(line string, reply []byte) (net.Conn, error) {
	c, err := net.DialTimeout("unix", "/control/storage.sock", 2*time.Second)
	if err != nil {
		return nil, err
	}
	c.SetDeadline(time.Now().Add(20 * time.Second))
	if _, err = io.WriteString(c, line+"\n"); err == nil {
		_, err = io.ReadFull(c, reply)
	}
	if err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// 开户时仅取回目录编号。已有身份缺少密钥时不得隐式重新开户。
func provision(uid int) (string, error) {
	var id [32]byte
	c, err := storageRequest(fmt.Sprintf("%d new", uid), id[:])
	if err != nil {
		return "", err
	}
	defer c.Close()
	if !validHandle.Match(id[:]) {
		return "", errors.New("无效存储编号")
	}
	return string(id[:]), nil
}

func acquireView(line string) (net.Conn, error) {
	var ack [1]byte
	c, err := storageRequest(line, ack[:])
	if err != nil {
		return nil, err
	}
	if ack[0] != '+' {
		c.Close()
		return nil, errors.New("存储未就绪")
	}
	return c, nil
}

// 先确认执行结束再归还视图。这里确认的是用户锁已释放，不代表 OSS 已回写。
func releaseView(c net.Conn) error {
	c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Write([]byte("-")); err != nil {
		return err
	}
	var ack [1]byte
	if _, err := io.ReadFull(c, ack[:]); err != nil {
		return err
	}
	if ack[0] != '+' {
		return errors.New("释放工作区失败")
	}
	return nil
}
