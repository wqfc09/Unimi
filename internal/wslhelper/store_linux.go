//go:build linux

package wslhelper

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

// CheckHome 检查启动和状态查询共用的 Linux 身份与目录边界。
func CheckHome(home string) error {
	if !validLinuxPath(home) {
		return errors.New("需要 WSL 用户拥有的私有 Linux Home 绝对路径")
	}
	actual, err := filepath.EvalSymlinks(home)
	if err != nil || actual != home {
		return errors.New("WSL Home 必须已存在，且路径不得穿过符号链接")
	}
	if os.Geteuid() == 0 {
		return errors.New("WSL 操作须使用普通 Linux 用户，请通过 --user 选择账户")
	}
	if err := privateDirectory(home); err != nil {
		return err
	}
	return requireLinuxFilesystem(home)
}

func storeDirectory(home string, create bool) (string, error) {
	if err := CheckHome(home); err != nil {
		return "", err
	}
	parent := filepath.Join(home, importsName)
	if create {
		if err := os.Mkdir(parent, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return "", err
		}
	}
	if err := privateDirectory(parent); err != nil {
		return "", err
	}
	return parent, requireLinuxFilesystem(parent)
}

func requireLinuxFilesystem(name string) error {
	var fs unix.Statfs_t
	if err := unix.Statfs(name, &fs); err != nil {
		return err
	}
	switch fs.Type {
	case unix.EXT4_SUPER_MAGIC, unix.BTRFS_SUPER_MAGIC, unix.XFS_SUPER_MAGIC, unix.F2FS_SUPER_MAGIC:
		return nil
	default:
		return errors.New("WSL Home 和工作副本须保存在 Linux 本机文件系统，Windows 磁盘映射不适用")
	}
}

func privateDirectory(name string) error {
	info, err := os.Lstat(name)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return fmt.Errorf("目录 %q 必须为当前 Linux 用户拥有的私有目录", name)
	}
	return nil
}
