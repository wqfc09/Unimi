package unimissh

import (
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"sync"
)

const stagingPrefix = ".unimi-sftp-"

// SFTP 允许并发、乱序写。任何写失败或未收到 CLOSE 就断开时，放弃整份文件。
type upload struct {
	root      *os.Root
	file      *os.File
	tmp, dest string
	mu        sync.Mutex
	failed    error
}

func stage(root *os.Root, dest string) (*upload, error) {
	if _, err := root.Lstat(dest); err == nil {
		return nil, os.ErrExist
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	tmp := filepath.Join(filepath.Dir(dest), stagingPrefix+rand.Text())
	file, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, err
	}
	return &upload{root: root, file: file, tmp: tmp, dest: dest}, nil
}

func (u *upload) WriteAt(p []byte, off int64) (int, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.failed != nil {
		return 0, u.failed
	}
	if off < 0 || off > maxFileBytes-int64(len(p)) {
		u.failed = errors.New("file exceeds transfer limit")
		return 0, u.failed
	}
	n, err := u.file.WriteAt(p, off)
	u.failed = err
	return n, err
}

func (u *upload) TransferError(err error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.failed = err
}

func (u *upload) Close() error {
	err := errors.Join(u.failed, u.file.Close())
	if err == nil {
		// 同目录硬链接原子发布，目标被其他写者抢先创建时保留原件。
		err = u.root.Link(u.tmp, u.dest)
	}
	return errors.Join(err, u.root.Remove(u.tmp))
}
