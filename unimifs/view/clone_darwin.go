package view

import (
	"golang.org/x/sys/unix"
	"os"
)

func clone(src *os.File, dst string) string {
	if unix.Fclonefileat(int(src.Fd()), unix.AT_FDCWD, dst, 0) == nil {
		return "clonefile"
	}
	return ""
}
