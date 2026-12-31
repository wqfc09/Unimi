package sftpdir

import (
	"context"

	"github.com/wqfc09/unimi/unimifs/sshfs"
)

// StartMount 复用已固定主机身份的 SSH 通道，传输中断由挂载句柄收尾。
func (d Directory) StartMount(ctx context.Context, binary, point string) *sshfs.Handle {
	return sshfs.Start(ctx, sshfs.Config{Binary: binary, Mountpoint: point, Source: d.Target.Address, Open: d.Target.OpenSFTPStream})
}
