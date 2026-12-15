package gateway

import (
	"io"
	"net"
	"testing"
	"time"
)

// 模拟 Storage 的归还协议。未收到卸载回执前不能让 bwrap 开始下一轮绑定，
// 即使对端断开，退出时的兜底清理也不能重复发送归还请求或遗留写锁。
func TestReleaseBlocksCreationUntilAck(t *testing.T) {
	for _, ack := range []bool{true, false} {
		s := &sharedWorkspaces{}
		client, storage := net.Pipe()
		lease := &workspaceLease{view: client}
		done := make(chan error, 1)
		go func() { done <- s.release(lease) }()
		storage.SetDeadline(time.Now().Add(2 * time.Second))
		var request [1]byte
		if _, err := io.ReadFull(storage, request[:]); err != nil || request[0] != '-' {
			t.Fatal("缺少归还请求", err)
		}
		if s.mounts.TryRLock() {
			t.Fatal("卸载未确认时允许创建会话")
		}
		if ack {
			if _, err := storage.Write([]byte("+")); err != nil {
				t.Fatal(err)
			}
		}
		storage.Close()
		if err := <-done; (err == nil) != ack {
			t.Fatal("未正确处理卸载回执", err)
		}
		if !s.mounts.TryRLock() {
			t.Fatal("归还后仍阻塞创建")
		}
		s.mounts.RUnlock()
		if err := s.release(lease); err != nil {
			t.Fatal("重复归还", err)
		}
	}
}
