// Package sshfs 管理外部 SSHFS 前台进程。调用方提供已授权的 SFTP 通道。
package sshfs

import (
	"context"
	"io"
)

type Config struct {
	Binary, Mountpoint string
	// Source 是宿主提供的展示名称，不参与授权。
	Source string
	// Open 应响应取消。通道归挂载句柄管理，Close 必须能中断读写。
	Open func(context.Context) (io.ReadWriteCloser, error)
	// Check 用于复核宿主授权或底层连接，必须响应上下文取消。未设置时仅探测挂载根元数据。
	Check func(context.Context) error
}

func Start(ctx context.Context, c Config) *Handle {
	return launch(ctx, c.Mountpoint, backend, c.Source, func(ctx context.Context, h *Handle) error { return c.mount(ctx, h) })
}
