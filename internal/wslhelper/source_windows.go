//go:build windows

package wslhelper

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
)

// OpenSource 固定本机卷上的源码目录；Windows 重解析点与网络路径不导入。
func OpenSource(source string) (*Source, error) {
	source = filepath.Clean(source)
	volume := filepath.VolumeName(source)
	if len(volume) != 2 || volume[1] != ':' || !filepath.IsAbs(source) || len(source) <= len(volume)+1 {
		return nil, errors.New("Windows 源必须是本机盘符下的绝对目录")
	}
	drive := volume + `\`
	ptr, err := windows.UTF16PtrFromString(drive)
	if err != nil {
		return nil, err
	}
	switch windows.GetDriveType(ptr) {
	case windows.DRIVE_FIXED, windows.DRIVE_REMOVABLE:
	default:
		return nil, errors.New("Windows 源必须位于本机固定或可移动磁盘")
	}
	parent, err := os.OpenRoot(drive)
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	name := filepath.ToSlash(source[len(volume)+1:])
	root, err := sourceDirectory(parent, name)
	if err != nil {
		return nil, err
	}
	return &Source{root: root}, nil
}

type Source struct{ root *os.Root }

func (s *Source) Close() error { return s.root.Close() }

func unsafeFile(info fs.FileInfo) bool {
	data, valid := info.Sys().(*syscall.Win32FileAttributeData)
	return !valid || data.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0 || !info.IsDir() && !info.Mode().IsRegular()
}

func sourceDirectory(base *os.Root, name string) (*os.Root, error) {
	if !fs.ValidPath(name) {
		return nil, fs.ErrInvalid
	}
	if name == "." {
		return base.OpenRoot(".")
	}
	parent := base
	for part := range strings.SplitSeq(name, "/") {
		info, err := parent.Lstat(part)
		if err == nil && (unsafeFile(info) || !info.IsDir()) {
			err = fmt.Errorf("拒绝读取重解析点或非普通目录 %q", part)
		}
		var child *os.Root
		if err == nil {
			child, err = parent.OpenRoot(part)
		}
		if parent != base {
			_ = parent.Close()
		}
		if err != nil {
			return nil, err
		}
		actual, err := child.Stat(".")
		if err != nil || unsafeFile(actual) || !os.SameFile(info, actual) {
			_ = child.Close()
			return nil, fmt.Errorf("无法确认 Windows 目录 %q 的身份", part)
		}
		parent = child
	}
	return parent, nil
}

func (s *Source) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) {
		return nil, fs.ErrInvalid
	}
	parent, err := sourceDirectory(s.root, path.Dir(name))
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	leaf := path.Base(name)
	info, err := parent.Lstat(leaf)
	if err != nil {
		return nil, err
	}
	if unsafeFile(info) {
		return nil, fmt.Errorf("拒绝导入重解析点或特殊文件 %q", name)
	}
	file, err := parent.Open(leaf)
	if err != nil {
		return nil, err
	}
	actual, err := file.Stat()
	if err != nil || unsafeFile(actual) || !os.SameFile(info, actual) {
		_ = file.Close()
		return nil, fmt.Errorf("无法确认 Windows 源文件 %q 的身份", name)
	}
	return file, nil
}

func (s *Source) ReadDir(name string) ([]fs.DirEntry, error) {
	file, err := s.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	entries, err := file.(*os.File).ReadDir(-1)
	if err != nil {
		return nil, err
	}
	for i, entry := range entries {
		entries[i] = sourceEntry{entry, s, path.Join(name, entry.Name())}
	}
	slices.SortFunc(entries, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	return entries, nil
}

type sourceEntry struct {
	fs.DirEntry
	source *Source
	name   string
}

func (e sourceEntry) Info() (fs.FileInfo, error) {
	file, err := e.source.Open(e.name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return file.Stat()
}
