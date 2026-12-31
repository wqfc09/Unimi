package unimifs

import (
	"context"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Directory 定义只读目录访问和文件范围读取。
type Directory interface {
	List(ctx context.Context, name string) ([]Entry, error)
	Stat(ctx context.Context, name string) (Entry, error)
	ReadRange(ctx context.Context, name string, offset, length int64) (data []byte, eof bool, err error)
}

// Entry 是目录项元数据；目录的 Size 固定为 0。
type Entry struct {
	Name    string    `json:"name"`
	IsDir   bool      `json:"isDir"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"modTime"`
}

// Local 使用宿主打开的 Root 访问本地目录；Root 由宿主负责关闭。
type Local struct {
	Root *os.Root
}

var _ Directory = Local{}

// CheckRange 校验范围参数，单次读取不超过 64 MiB。
func CheckRange(offset, length int64) error {
	if offset < 0 || length < 0 {
		return errors.New("读取偏移和长度不能为负数")
	}
	if length > MaxFileBytes {
		return errors.New("单次读取不能超过 64 MiB")
	}
	return nil
}

// List 列出目录项，按名称排序，跳过暂存名、链接和特殊文件。
func (l Local) List(ctx context.Context, name string) ([]Entry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if l.Root == nil {
		return nil, errors.New("未打开根目录")
	}
	if name != "." {
		if err := CheckPath(name); err != nil {
			return nil, err
		}
	}

	local, err := filepath.Localize(name)
	if err != nil {
		return nil, err
	}
	info, err := l.Root.Lstat(local)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errors.New("需要目录路径")
	}
	f, err := l.Root.Open(local)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	entries := make([]Entry, 0)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		batch, err := f.Readdir(256)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		for _, item := range batch {
			if strings.HasPrefix(item.Name(), ".unimifs-") || (!item.IsDir() && !item.Mode().IsRegular()) {
				continue
			}
			entries = append(entries, localEntry(item.Name(), item))
		}
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Name < entries[j].Name
	})
	return entries, nil
}

// Stat 返回目录项元数据，拒绝末级符号链接和特殊文件。
func (l Local) Stat(ctx context.Context, name string) (Entry, error) {
	if err := ctx.Err(); err != nil {
		return Entry{}, err
	}
	if l.Root == nil {
		return Entry{}, errors.New("未打开根目录")
	}
	if name != "." {
		if err := CheckPath(name); err != nil {
			return Entry{}, err
		}
	}

	local, err := filepath.Localize(name)
	if err != nil {
		return Entry{}, err
	}
	info, err := l.Root.Lstat(local)
	if err != nil {
		return Entry{}, err
	}
	if !info.Mode().IsRegular() && !info.IsDir() {
		return Entry{}, os.ErrPermission
	}
	return localEntry(path.Base(name), info), nil
}
func localEntry(name string, info os.FileInfo) Entry {
	entry := Entry{Name: name, IsDir: info.IsDir(), ModTime: info.ModTime()}
	if !info.IsDir() {
		entry.Size = info.Size()
	}
	return entry
}

// ReadRange 读取文件指定范围，返回原始字节并检测读取期间的文件变化。
func (l Local) ReadRange(ctx context.Context, name string, offset, length int64) (data []byte, eof bool, err error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if l.Root == nil {
		return nil, false, errors.New("未打开根目录")
	}
	if err := CheckRange(offset, length); err != nil {
		return nil, false, err
	}

	f, info, err := OpenSource(l.Root, name)
	if err != nil {
		return nil, false, err
	}
	defer func() {
		err = errors.Join(err, f.Close())
	}()

	if err := ctx.Err(); err != nil {
		return nil, false, err
	}

	size := info.Size()
	if offset >= size {
		return []byte{}, true, nil
	}
	data = make([]byte, min(length, size-offset))
	for pos := 0; pos < len(data); pos += 1 << 20 {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		if _, err := f.ReadAt(data[pos:min(pos+1<<20, len(data))], offset+int64(pos)); err != nil {
			return nil, false, err
		}
	}
	local, localErr := filepath.Localize(name)
	if localErr != nil {
		return nil, false, localErr
	}
	pathInfo, pathErr := l.Root.Lstat(local)
	if pathErr != nil {
		return nil, false, errors.Join(errors.New("读取期间源文件发生变化"), pathErr)
	}
	if !pathInfo.Mode().IsRegular() ||
		!os.SameFile(info, pathInfo) ||
		pathInfo.Size() != size ||
		!pathInfo.ModTime().Equal(info.ModTime()) {
		return nil, false, errors.New("读取期间源文件发生变化")
	}

	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	eof = offset+int64(len(data)) >= size
	return data, eof, nil
}
