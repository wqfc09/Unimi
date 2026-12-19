package app

import "golang.org/x/sys/unix"

const supportsSSHPasswordFD = true

func isAnonymousSSHPipe(_ int, status unix.Stat_t) bool {
	return status.Dev == 0 && status.Nlink == 0
}
