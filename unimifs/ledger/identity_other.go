//go:build !darwin && !linux

package ledger

import "errors"

func rootID(string) (string, error) {
	return "", errors.New("版本工作目录仅支持 macOS 与 Linux，Windows 使用 WSL2")
}
