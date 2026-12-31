// Package sftpdir 访问由 UnimiSSH 服务端限定根目录的 SFTP 视图。
package sftpdir

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"

	"github.com/wqfc09/unimi/internal/unimissh"
	"github.com/wqfc09/unimi/unimifs"
)

type Directory struct {
	Target unimissh.ClientConfig
}

func (d Directory) List(ctx context.Context, name string) ([]fs.FileInfo, error) {
	if name != "." {
		if err := unimifs.CheckPath(name); err != nil {
			return nil, err
		}
	}
	client, err := d.Target.OpenSFTP(ctx)
	if err != nil {
		return nil, err
	}
	defer client.Close()
	return client.ReadDir(name)
}

func (d Directory) Get(ctx context.Context, remote string, root *os.Root, local string) error {
	if err := unimifs.CheckPath(remote); err != nil {
		return err
	}
	client, err := d.Target.OpenSFTP(ctx)
	if err != nil {
		return err
	}
	defer client.Close()
	info, err := client.Stat(remote)
	if err != nil {
		return err
	}
	if err := unimifs.CheckSource(info); err != nil {
		return err
	}
	return unimifs.ReceiveNew(ctx, root, local, info.Size(), func(out io.Writer) error {
		f, err := client.Open(remote)
		if err != nil {
			return err
		}
		defer f.Close()
		if _, err = io.CopyN(out, f, info.Size()); err != nil {
			return err
		}
		after, err := client.Stat(remote)
		if err != nil {
			return err
		}
		if after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) || after.Mode() != info.Mode() {
			return errors.New("传输时远端文件发生变化")
		}
		return nil
	})
}

func (d Directory) Put(ctx context.Context, root *os.Root, local, remote string) error {
	if err := unimifs.CheckPath(remote); err != nil {
		return err
	}
	f, info, err := unimifs.OpenSource(root, local)
	if err != nil {
		return err
	}
	defer f.Close()
	client, err := d.Target.OpenSFTP(ctx)
	if err != nil {
		return err
	}
	defer client.Close()
	dest, err := client.OpenFile(remote, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		return err
	}
	// UnimiSSH 以文件 CLOSE 作为发布请求。失败时只断开连接，避免发布半份内容。
	if _, err = io.CopyN(dest, f, info.Size()); err != nil {
		return err
	}
	after, err := f.Stat()
	if err != nil {
		return err
	}
	if after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) {
		return errors.New("传输时本地文件发生变化")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := dest.Close(); err != nil {
		return fmt.Errorf("远端发布结果未知，请先核对目标文件再决定是否重试: %w", err)
	}
	return nil
}
