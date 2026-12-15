package gateway

import (
	"errors"
	"testing"
	"time"
)

func TestBashRateAndSharedConcurrency(t *testing.T) {
	l := &limits{global: 2, perUser: 1, rate: 10, burst: 3, users: map[string]*userLimit{}}
	now := time.Now()
	alice, _ := l.acquire("alice", true, now)
	bob, _ := l.acquire("bob", false, now)
	if alice == nil || bob == nil {
		t.Fatal("两个用户应能并行")
	}
	if release, retry := l.acquire("alice", false, now); release != nil || retry != 1 {
		t.Fatal("文件工具应占用同一用户的并发预算")
	}
	if release, retry := l.acquire("charlie", true, now); release != nil || retry != 1 {
		t.Fatal("全局并发已满")
	}
	alice()
	bob()
	for range 2 {
		release, _ := l.acquire("alice", true, now)
		if release == nil {
			t.Fatal("被并发拒绝的请求不应扣除令牌")
		}
		release()
	}
	if release, retry := l.acquire("alice", true, now); release != nil || retry != 6 {
		t.Fatal("第三条 Bash 耗尽初始令牌，下一枚令牌应在 6 秒后补齐")
	}
	file, _ := l.acquire("alice", false, now)
	if file == nil {
		t.Fatal("Bash 频率限制不应阻塞文件操作")
	}
	file()
	release, _ := l.acquire("alice", true, now.Add(6*time.Second))
	if release == nil {
		t.Fatal("频率预算未恢复")
	}
	release()
}

func TestFilePathBoundary(t *testing.T) {
	for _, test := range []struct {
		path, result string
		write        bool
		err          error
	}{
		{"报告/a.txt", "/workspace/报告/a.txt", true, nil},
		{"/official/example.txt", "/official/example.txt", false, nil},
		{"/official/example.txt", "", true, forbidden},
		{"/workspace/../official/example.txt", "", false, badPath},
		{"/workspace-other/a", "", false, forbidden},
		{"/workspace/\x00", "", false, badPath},
		{`..\bob\a`, "", false, badPath},
	} {
		if result, err := filePath(test.path, test.write); result != test.result || !errors.Is(err, test.err) {
			t.Errorf("filePath(%q) = %q, %v", test.path, result, err)
		}
	}
}
