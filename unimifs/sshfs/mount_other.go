//go:build !linux && !darwin

package sshfs

import (
	"context"
	"errors"
)

const backend = "unsupported"

func (c Config) mount(context.Context, *Handle) error {
	return errors.New("请在 Linux、WSL2 或 macOS 内挂载，或用 list/get 取到普通目录")
}
