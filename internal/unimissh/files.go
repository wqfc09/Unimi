package unimissh

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/pkg/sftp"
)

const maxFileBytes = 64 << 20

func localName(remote string) (string, error) {
	name := strings.TrimPrefix(remote, "/")
	if name == "" {
		return ".", nil
	}
	if strings.Contains(name, "\\") || strings.Contains(name, ":") {
		return "", os.ErrPermission
	}
	for part := range strings.SplitSeq(name, "/") {
		if strings.HasPrefix(strings.ToLower(part), stagingPrefix) {
			return "", os.ErrPermission
		}
	}
	return filepath.Localize(name)
}

type download struct {
	*io.SectionReader
	io.Closer
}

func openDownload(root *os.Root, name string) (*download, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, os.ErrPermission
	}
	file, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	current, err := file.Stat()
	if err != nil || !os.SameFile(info, current) || current.Size() > maxFileBytes {
		file.Close()
		return nil, errors.Join(err, errors.New("file changed or exceeds transfer limit"))
	}
	return &download{io.NewSectionReader(file, 0, current.Size()), file}, nil
}

type fileView struct {
	root         *os.Root
	read, create bool
}

func (v fileView) serve(ch io.ReadWriteCloser) {
	server := sftp.NewRequestServer(ch, sftp.Handlers{FileGet: v, FilePut: v, FileCmd: v, FileList: v})
	server.Serve()
}

func (v fileView) Fileread(r *sftp.Request) (io.ReaderAt, error) {
	if !v.read {
		return nil, os.ErrPermission
	}
	name, err := localName(r.Filepath)
	if err != nil {
		return nil, err
	}
	return openDownload(v.root, name)
}

func (v fileView) Filewrite(r *sftp.Request) (io.WriterAt, error) {
	flags := r.Pflags()
	if !v.create || !flags.Write || !flags.Creat || flags.Append {
		return nil, os.ErrPermission
	}
	name, err := localName(r.Filepath)
	if err != nil {
		return nil, err
	}
	return stage(v.root, name)
}

func (fileView) Filecmd(*sftp.Request) error { return os.ErrPermission }

type entries []os.FileInfo

func (list entries) ListAt(out []os.FileInfo, off int64) (int, error) {
	if off >= int64(len(list)) {
		return 0, io.EOF
	}
	return copy(out, list[off:]), nil
}

func (v fileView) Filelist(r *sftp.Request) (sftp.ListerAt, error) {
	if !v.read {
		return nil, os.ErrPermission
	}
	name, err := localName(r.Filepath)
	if err != nil {
		return nil, err
	}
	switch r.Method {
	case "Stat":
		info, err := v.root.Lstat(name)
		if err != nil {
			return nil, err
		}
		return entries{info}, nil
	case "List":
		dir, err := v.root.Open(name)
		if err != nil {
			return nil, err
		}
		return &directoryPage{File: dir}, nil
	}
	return nil, os.ErrPermission
}

// 每个 SFTP 目录句柄按 READDIR 的顺序消费，CLOSE 交给请求服务器。
type directoryPage struct {
	*os.File
	offset int64
}

func (d *directoryPage) ListAt(out []os.FileInfo, off int64) (int, error) {
	if off != d.offset {
		return 0, errors.New("目录读取偏移不连续")
	}
	for {
		items, err := d.Readdir(len(out))
		n := 0
		for _, item := range items {
			if !strings.HasPrefix(strings.ToLower(item.Name()), stagingPrefix) {
				out[n] = item
				n++
			}
		}
		if n > 0 || err != nil {
			d.offset += int64(n)
			return n, err
		}
	}
}
