//go:build windows

package main

import (
	"context"
	"io"
	"os/exec"
	"path/filepath"
	"time"

	"golang.org/x/sys/windows"
)

func systemWSL(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, args ...string) error {
	dir, err := windows.GetSystemDirectory()
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, filepath.Join(dir, "wsl.exe"), args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	cmd.WaitDelay = 3 * time.Second
	return cmd.Run()
}
