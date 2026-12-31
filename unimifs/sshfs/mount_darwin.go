package sshfs

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

const backend = "macFUSE FSKit"
const backendOptions = ",backend=fskit"

func unmountTool() (string, error) {
	if _, err := os.Stat("/Library/Filesystems/macfuse.fs"); err != nil {
		return "", fmt.Errorf("macFUSE 不可用: %w", err)
	}
	return "/sbin/umount", unix.Access("/sbin/umount", unix.X_OK)
}

func mounted(point string) (volume, error) {
	n, err := unix.Getfsstat(nil, unix.MNT_NOWAIT)
	if err != nil {
		return volume{}, err
	}
	entries := make([]unix.Statfs_t, n+8)
	n, err = unix.Getfsstat(entries, unix.MNT_NOWAIT)
	if err != nil {
		return volume{}, err
	}
	if n >= len(entries) {
		return volume{}, errors.New("挂载表发生变化，无法核实归属")
	}
	var found volume
	for _, v := range entries[:n] {
		if unix.ByteSliceToString(v.Mntonname[:]) != point {
			continue
		}
		if found.id != "" {
			return volume{}, errors.New("同一路径存在多层挂载")
		}
		kind := strings.ToLower(unix.ByteSliceToString(v.Fstypename[:]))
		const required = unix.MNT_RDONLY | unix.MNT_NOSUID | unix.MNT_NODEV | unix.MNT_NOEXEC
		found = volume{id: fmt.Sprint(v.Fsid), source: unix.ByteSliceToString(v.Mntfromname[:]), safe: strings.Contains(kind, "fuse") && v.Flags&required == required}
	}
	return found, nil
}
