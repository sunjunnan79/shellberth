package gateway

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestDynamicAccounts(t *testing.T) {
	root := t.TempDir()
	load := func() *directory {
		d, err := openDirectory(root, testProvision, bytes.Repeat([]byte("a"), 64))
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	d := load()
	if len(d.users) != 0 || len(d.records) != 0 {
		t.Fatal("新登记卷必须为空")
	}
	tokens := newTokenStore()
	// 并发重复创建只能产生一条记录。首个 UID 从 10000 开始。
	var wg sync.WaitGroup
	keys := make(chan string, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			raw, err := d.change("new_user", false, tokens)
			if err == nil {
				keys <- raw
			} else if !errors.Is(err, errOccupied) {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	close(keys)
	if len(keys) != 1 || d.records["new_user"].UID != 10000 {
		t.Fatal("并发创建或 UID 分配错误")
	}
	original := d.records["new_user"].Handle
	old := sha256.Sum256([]byte(<-keys))
	tokens.issue(d.users[old], nil)
	next, err := d.change("new_user", true, tokens)
	if err != nil || len(tokens.active) != 0 {
		t.Fatal("轮换未撤销令牌", err)
	}
	fresh := load()
	rec := fresh.records["new_user"]
	if fresh.users[old].ID != "" || fresh.users[sha256.Sum256([]byte(next))].UID != 10000 ||
		rec.Handle != original {
		t.Fatal("重启后身份或工作区编号不一致")
	}
}

// 测试使用确定性的编号，不要求真实存储进程。
func testProvision(uid int) (string, error) { return fmt.Sprintf("%032x", uid), nil }

// 后端分配失败不能发布半个用户，旧注册记录也不得自动覆盖成新目录。
func TestStorageFailClosed(t *testing.T) {
	root := t.TempDir()
	admin := bytes.Repeat([]byte("a"), 64)
	down := errors.New("未连接存储")
	d, err := openDirectory(root, func(int) (string, error) { return "", down }, admin)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = d.change("alice", false, newTokenStore()); !errors.Is(err, down) || len(d.records) != 0 {
		t.Fatal("存储不可用时不应发布账户", err)
	}
	path := filepath.Join(root, "alice.json")
	old := []byte(`{"id":"alice","uid":10000,"api_key_sha256":[1],"workspace_key":"AQID"}`)
	if err = os.WriteFile(path, old, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = openDirectory(root, testProvision, admin); err == nil {
		t.Fatal("旧账户未迁移却允许启动")
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, old) {
		t.Fatal("旧账户记录被修改")
	}
}
