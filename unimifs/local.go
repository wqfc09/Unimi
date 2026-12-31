// Package unimifs 提供只读目录、范围读取和本地仅新增交付。
package unimifs

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

const MaxFileBytes = 64 << 20

func CheckPath(name string) error {
	if name == "." || !fs.ValidPath(name) || strings.ContainsAny(name, "\\:\x00") {
		return errors.New("需要根目录内的相对文件路径")
	}
	return nil
}

func CheckSource(info fs.FileInfo) error {
	if !info.Mode().IsRegular() || info.Size() < 0 || info.Size() > MaxFileBytes {
		return errors.New("仅可传输不超过 64 MiB 的普通文件")
	}
	return nil
}

// OpenSource 在打开前排除设备和管道，再核对实际打开的对象。
func OpenSource(root *os.Root, name string) (*os.File, fs.FileInfo, error) {
	if err := CheckPath(name); err != nil {
		return nil, nil, err
	}
	local, err := filepath.Localize(name)
	if err != nil {
		return nil, nil, err
	}
	info, err := root.Lstat(local)
	if err != nil {
		return nil, nil, err
	}
	if err := CheckSource(info); err != nil {
		return nil, nil, err
	}
	f, err := root.Open(local)
	if err != nil {
		return nil, nil, err
	}
	current, err := f.Stat()
	if err != nil || !os.SameFile(info, current) || current.Size() != info.Size() {
		f.Close()
		return nil, nil, errors.Join(err, errors.New("打开时源文件发生变化"))
	}
	return f, current, nil
}

type boundedWriter struct {
	ctx       context.Context
	file      *os.File
	remaining int64
	err       error
}

func (w *boundedWriter) Write(p []byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	if int64(len(p)) > w.remaining {
		w.err = errors.New("接收数据超过声明大小")
		return 0, w.err
	}
	n, err := w.file.Write(p)
	w.remaining -= int64(n)
	w.err = err
	return n, err
}

// ReceiveNew 要求发送端在返回成功前完成版本核对。只在文件收齐后以硬链接发布。
func ReceiveNew(ctx context.Context, root *os.Root, name string, size int64, receive func(io.Writer) error) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := CheckPath(name); err != nil {
		return err
	}
	if size < 0 || size > MaxFileBytes {
		return errors.New("文件大小超过 64 MiB 或无效")
	}
	local, err := filepath.Localize(name)
	if err != nil {
		return err
	}
	if _, err := root.Lstat(local); err == nil {
		return os.ErrExist
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	tmp := filepath.Join(filepath.Dir(local), ".unimifs-"+rand.Text())
	f, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, root.Remove(tmp)) }()
	w := &boundedWriter{ctx: ctx, file: f, remaining: size}
	err = receive(w)
	if err == nil {
		err = w.err
	}
	if err == nil {
		var info fs.FileInfo
		info, err = f.Stat()
		if err == nil && info.Size() != size {
			err = io.ErrUnexpectedEOF
		}
	}
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close(), ctx.Err()); err != nil {
		return err
	}
	return root.Link(tmp, local)
}
