//go:build windows

package main

import (
	"context"
	"io"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

func systemWSL(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, args ...string) error {
	dir, err := windows.GetSystemDirectory()
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, filepath.Join(dir, "wsl.exe"), args...)
	// 托盘会先枚举发行版，再查询状态；两次都复用调用者的输出管道。
	if args[0] == "--list" || args[len(args)-1] == "status" {
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	cmd.WaitDelay = 3 * time.Second
	return cmd.Run()
}
