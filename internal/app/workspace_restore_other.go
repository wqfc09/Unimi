//go:build !darwin && !linux

package app

import "errors"

func restoreAvailableSpace(string) (uint64, error) {
	return 0, errors.New("当前平台不支持 restic 取件")
}
