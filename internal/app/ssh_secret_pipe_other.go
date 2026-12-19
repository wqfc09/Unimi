//go:build !darwin && !linux

package app

import "golang.org/x/sys/unix"

const supportsSSHPasswordFD = false

func isAnonymousSSHPipe(_ int, _ unix.Stat_t) bool { return false }
