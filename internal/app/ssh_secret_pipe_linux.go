package app

import "golang.org/x/sys/unix"

const supportsSSHPasswordFD = true

func isAnonymousSSHPipe(fd int, _ unix.Stat_t) bool {
	var filesystem unix.Statfs_t
	return unix.Fstatfs(fd, &filesystem) == nil && filesystem.Type == unix.PIPEFS_MAGIC
}
