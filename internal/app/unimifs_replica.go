package app

import (
	"context"
	"io"
	"os"
	"path/filepath"

	"github.com/wqfc09/unimi/internal/unimifs/dirbridge"
	files "github.com/wqfc09/unimi/plugins/filesystem-files"
	"github.com/wqfc09/unimi/unimifs"
	"github.com/wqfc09/unimi/unimifs/sshfs"
)

// ReplicaDirectory 提供实例当前工作副本的只读视图。身份来自宿主，路径只由物化器解析。
type ReplicaDirectory struct {
	Checkout          *files.CheckoutManager
	Replica, Baseline string
}

func (d ReplicaDirectory) workdir(ctx context.Context) (string, error) {
	if d.Checkout == nil {
		return "", os.ErrInvalid
	}
	owner, err := checkoutCaller(ctx)
	if err != nil {
		return "", err
	}
	return d.Checkout.ReplicaWorkdir(ctx, d.Replica, owner, d.Baseline)
}

func (d ReplicaDirectory) local(ctx context.Context) (unimifs.Local, error) {
	path, err := d.workdir(ctx)
	if err != nil {
		return unimifs.Local{}, err
	}
	root, err := os.OpenRoot(path)
	return unimifs.Local{Root: root}, err
}

func (d ReplicaDirectory) List(ctx context.Context, name string) ([]unimifs.Entry, error) {
	l, err := d.local(ctx)
	if err != nil {
		return nil, err
	}
	defer l.Root.Close()
	return l.List(ctx, name)
}

func (d ReplicaDirectory) Stat(ctx context.Context, name string) (unimifs.Entry, error) {
	l, err := d.local(ctx)
	if err != nil {
		return unimifs.Entry{}, err
	}
	defer l.Root.Close()
	return l.Stat(ctx, name)
}

func (d ReplicaDirectory) ReadRange(ctx context.Context, name string, offset, length int64) ([]byte, bool, error) {
	l, err := d.local(ctx)
	if err != nil {
		return nil, false, err
	}
	defer l.Root.Close()
	return l.ReadRange(ctx, name, offset, length)
}

// SFTP 已打开的文件也要响应租约释放。限制读取范围到打开时的长度。
type replicaReader struct {
	io.Closer
	reader *io.SectionReader
	dir    ReplicaDirectory
	ctx    context.Context
}

func (r *replicaReader) ReadAt(p []byte, off int64) (int, error) {
	if _, err := r.dir.workdir(r.ctx); err != nil {
		return 0, err
	}
	return r.reader.ReadAt(p, off)
}

func (d ReplicaDirectory) OpenReader(ctx context.Context, name string) (io.ReaderAt, error) {
	l, err := d.local(ctx)
	if err != nil {
		return nil, err
	}
	defer l.Root.Close()
	f, info, err := unimifs.OpenSource(l.Root, name)
	if err != nil {
		return nil, err
	}
	return &replicaReader{f, io.NewSectionReader(f, 0, info.Size()), d, ctx}, nil
}

func (d ReplicaDirectory) Mount(ctx context.Context, binary, point string) *sshfs.Handle {
	return sshfs.Start(ctx, sshfs.Config{Binary: binary, Mountpoint: point, Source: d.Replica,
		Open: func(ctx context.Context) (io.ReadWriteCloser, error) {
			path, err := d.workdir(ctx)
			if err != nil {
				return nil, err
			}
			dest, err := filepath.EvalSymlinks(point)
			if err != nil {
				return nil, err
			}
			rel, err := filepath.Rel(path, dest)
			if err != nil || filepath.IsLocal(rel) {
				return nil, os.ErrInvalid
			}
			return dirbridge.Open(ctx, d)
		},
		Check: func(ctx context.Context) error { _, err := d.workdir(ctx); return err },
	})
}
