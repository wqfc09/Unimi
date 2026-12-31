//go:build darwin || linux

package ledger

import (
	"fmt"
	"os"
	"syscall"
)

func rootID(dir string) (string, error) {
	f, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	if !f.IsDir() {
		return "", ErrChanged
	}
	stat := f.Sys().(*syscall.Stat_t)
	return fmt.Sprintf("%d:%d", stat.Dev, stat.Ino), nil
}
