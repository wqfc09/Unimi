//go:build !windows

package main

import (
	"context"
	"errors"
	"io"
)

func systemWSL(context.Context, io.Reader, io.Writer, io.Writer, ...string) error {
	return errors.New("WSL Helper 需要在 Windows 上运行")
}
