//go:build !linux

package wslhelper

import "errors"

func storeDirectory(string, bool) (string, error) {
	return "", errors.New("WSL 工作副本接收需要 Linux Unimi")
}
func privateDirectory(string) error       { return errors.New("WSL 工作副本需要 Linux Unimi") }
func requireLinuxFilesystem(string) error { return errors.New("WSL 工作副本需要 Linux Unimi") }
