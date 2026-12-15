package gateway

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sync"

	"shellberth/gateway/internal/config"
)

// 登记卷只保留身份、API Key 摘要和工作区编号。
var validOwner = regexp.MustCompile("^[a-z][a-z0-9_]{0,30}$")
var errOccupied = errors.New("用户已存在")
var errMissing = errors.New("用户不存在")

type accountRecord struct {
	ID     string `json:"id"`
	UID    int    `json:"uid"`
	Hash   digest `json:"api_key_sha256"`
	Handle string `json:"workspace_id"`
}

type directory struct {
	sync.RWMutex
	admin   digest
	root    string
	create  func(int) (string, error)
	writer  sync.Mutex
	records map[string]accountRecord
	users   map[digest]config.User
	used    map[int]bool
	next    int
}

// 启动时检查整个索引。旧格式必须先离线转换。
func openDirectory(root string, create func(int) (string, error), admin []byte) (*directory, error) {
	if len(admin) != 64 {
		return nil, errors.New("管理员密钥格式错误")
	}
	d := &directory{admin: sha256.Sum256(admin), root: root, create: create, next: 10000,
		records: make(map[string]accountRecord), users: make(map[digest]config.User),
		used: make(map[int]bool)}
	files, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		if filepath.Ext(f.Name()) != ".json" {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(root, f.Name()))
		if err != nil {
			return nil, err
		}
		var rec accountRecord
		if json.Unmarshal(raw, &rec) != nil || !validOwner.MatchString(rec.ID) || rec.ID+".json" != f.Name() ||
			rec.UID < 10000 || rec.UID > 60000 || d.used[rec.UID] || rec.Hash == (digest{}) {
			return nil, fmt.Errorf("用户记录无效 %s", f.Name())
		}
		if _, ok := d.records[rec.ID]; ok || d.users[rec.Hash].ID != "" {
			return nil, errOccupied
		}
		if !validHandle.MatchString(rec.Handle) {
			return nil, fmt.Errorf("旧账户 %s 需先离线迁移，拒绝分配空工作区", rec.ID)
		}
		d.install(rec)
	}
	return d, nil
}

func (d *directory) install(rec accountRecord) {
	d.records[rec.ID] = rec
	d.users[rec.Hash] = config.User{ID: rec.ID, UID: rec.UID, GID: rec.UID}
	d.used[rec.UID] = true
}

// 持写锁串行分配 UID 和切换凭据。轮换仅更新 API Key 摘要，保留原 UID 和工作区编号。
// 磁盘先提交，随后更新内存并使旧令牌失效。调用方遇到响应丢失时可再次轮换。
func (d *directory) change(id string, rotate bool, tokens *tokenStore) (string, error) {
	d.writer.Lock()
	defer d.writer.Unlock()
	// 写操作单独串行，等待存储开户时允许已有用户继续鉴权。
	d.Lock()
	defer d.Unlock()
	rec, exists := d.records[id]
	if rotate && !exists {
		return "", errMissing
	}
	if !rotate {
		if exists {
			return "", errOccupied
		}
		for d.used[d.next] {
			d.next++
		}
		if d.next > 60000 {
			return "", errors.New("可用 UID 已耗尽")
		}
		uid := d.next
		d.Unlock()
		handle, err := d.create(uid)
		d.Lock()
		if err != nil {
			return "", err
		}
		rec = accountRecord{ID: id, UID: uid, Handle: handle}
	}
	old := rec.Hash
	raw := base64.RawURLEncoding.EncodeToString(randBytes())
	rec.Hash = sha256.Sum256([]byte(raw))
	if err := d.saveRecord(rec); err != nil {
		return "", err
	}
	if rotate {
		delete(d.users, old)
		tokens.revokeUser(id)
	}
	d.install(rec)
	// rename 成功后内存必须与文件保持一致，即使目录同步发生错误也不能回退到旧凭据。
	dir, err := os.Open(d.root)
	if err != nil {
		return "", err
	}
	if err := errors.Join(dir.Sync(), dir.Close()); err != nil {
		return "", err
	}
	return raw, nil
}

// 在登记卷内创建仅属主可读写的临时文件，写完并同步后再原子替换账户记录。
// 任何一步失败都保留旧记录。父目录由 change 在更新内存索引后同步。
func (d *directory) saveRecord(rec accountRecord) error {
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(d.root, ".pending-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if _, err = file.Write(data); err == nil {
		err = file.Sync()
	}
	if err := errors.Join(err, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), filepath.Join(d.root, rec.ID+".json"))
}
