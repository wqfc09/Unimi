package view

import (
	"golang.org/x/sys/unix"
	"os"
)

func clone(src *os.File, dst string) string {
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return ""
	}
	err = unix.IoctlFileClone(int(out.Fd()), int(src.Fd()))
	if closeErr := out.Close(); err == nil && closeErr == nil {
		return "ficlone"
	}
	os.Remove(dst)
	return ""
}
