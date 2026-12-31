// Package dirbridge 将宿主授权的只读目录交给 SSHFS 的 passive 管道，不开监听端口。
package dirbridge

import (
	"context"
	"io"
	"net"
	"os"
	"strings"
	"time"

	"github.com/pkg/sftp"
	"github.com/wqfc09/unimi/unimifs"
)

type Source interface {
	unimifs.Directory
	OpenReader(context.Context, string) (io.ReaderAt, error)
}

type view struct {
	ctx context.Context
	dir Source
}

func Open(ctx context.Context, dir Source) (io.ReadWriteCloser, error) {
	root, err := dir.Stat(ctx, ".")
	if err != nil {
		return nil, err
	}
	if !root.IsDir {
		return nil, os.ErrInvalid
	}
	client, server := net.Pipe()
	v := view{ctx, dir}
	srv := sftp.NewRequestServer(server, sftp.Handlers{FileGet: v, FileList: v, FilePut: v, FileCmd: v})
	go func() {
		defer srv.Close()
		stop := context.AfterFunc(ctx, func() { server.Close() })
		defer stop()
		srv.Serve()
	}()
	return client, nil
}

func (view) Filewrite(*sftp.Request) (io.WriterAt, error) { return nil, os.ErrPermission }
func (view) Filecmd(*sftp.Request) error                  { return os.ErrPermission }

func (v view) Fileread(r *sftp.Request) (io.ReaderAt, error) {
	return v.dir.OpenReader(v.ctx, strings.TrimPrefix(r.Filepath, "/"))
}

type info struct{ e unimifs.Entry }

func (i info) Name() string       { return i.e.Name }
func (i info) Size() int64        { return i.e.Size }
func (i info) ModTime() time.Time { return i.e.ModTime }
func (i info) IsDir() bool        { return i.e.IsDir }
func (i info) Sys() any           { return nil }
func (i info) Mode() os.FileMode {
	if i.e.IsDir {
		return os.ModeDir | 0500
	}
	return 0400
}

type entries []unimifs.Entry

func (items entries) ListAt(out []os.FileInfo, off int64) (int, error) {
	if off >= int64(len(items)) {
		return 0, io.EOF
	}
	n := min(len(out), len(items)-int(off))
	for i := range n {
		out[i] = info{items[int(off)+i]}
	}
	return n, nil
}
func (v view) Filelist(r *sftp.Request) (sftp.ListerAt, error) {
	name := strings.TrimPrefix(r.Filepath, "/")
	if name == "" {
		name = "."
	}
	switch r.Method {
	case "Stat":
		entry, err := v.dir.Stat(v.ctx, name)
		if err != nil {
			return nil, err
		}
		return entries{entry}, nil
	case "List":
		items, err := v.dir.List(v.ctx, name)
		return entries(items), err
	}
	return nil, os.ErrPermission
}
