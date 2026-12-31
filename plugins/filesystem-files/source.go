package files

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/wqfc09/unimi/core/contract/errs"
	sourcecontract "github.com/wqfc09/unimi/core/contract/roles/source"
)

const maxWriteBytes = 1 << 20

func (m *Module) Kind() string { return "local" }

func (m *Module) normalizePath(input string) (string, error) {
	if input == "" || strings.ContainsRune(input, '\x00') {
		return "", invalidPath()
	}
	var relative string
	if filepath.IsAbs(input) {
		cleaned := filepath.Clean(input)
		var err error
		relative, err = filepath.Rel(m.rootPath, cleaned)
		if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			return "", errs.New(errs.PermissionDenied, "outside_root", "绝对路径超出配置的本机文件根目录")
		}
	} else {
		relative = input
	}
	relative = filepath.ToSlash(relative)
	if !fs.ValidPath(relative) {
		return "", invalidPath()
	}
	return relative, nil
}

func (m *Module) Stat(ctx context.Context, input string) (sourcecontract.Info, error) {
	if err := contextError(ctx); err != nil {
		return sourcecontract.Info{}, err
	}
	relative, err := m.normalizePath(input)
	if err != nil {
		return sourcecontract.Info{}, err
	}
	info, err := m.root.Lstat(filepath.FromSlash(relative))
	if err != nil {
		return sourcecontract.Info{}, fileError(ctx, err, errs.SideEffectNone)
	}
	return m.info(relative, info)
}

func (m *Module) info(relative string, info fs.FileInfo) (sourcecontract.Info, error) {
	link := ""
	revision := metadataRevision(info)
	if info.Mode()&fs.ModeSymlink != 0 {
		target, err := m.root.Readlink(filepath.FromSlash(relative))
		if err != nil {
			return sourcecontract.Info{}, fileError(context.Background(), err, errs.SideEffectNone)
		}
		link = target
		revision = "link:" + target
	}
	return sourcecontract.Info{
		Path: relative, Size: info.Size(), Mode: info.Mode(), ModTime: info.ModTime(),
		Revision: revision, IsDir: info.IsDir(), Link: link,
	}, nil
}

func metadataRevision(info fs.FileInfo) string {
	kind := "file"
	if info.IsDir() {
		kind = "dir"
	}
	return fmt.Sprintf("%s:%d:%d:%o", kind, info.ModTime().UnixNano(), info.Size(), info.Mode().Perm())
}

func (m *Module) List(ctx context.Context, input string, opt sourcecontract.ListOpt) ([]sourcecontract.Info, error) {
	if err := contextError(ctx); err != nil {
		return nil, err
	}
	relative, err := m.normalizePath(input)
	if err != nil {
		return nil, err
	}
	stat, err := m.root.Stat(filepath.FromSlash(relative))
	if err != nil {
		return nil, fileError(ctx, err, errs.SideEffectNone)
	}
	if !stat.IsDir() {
		return nil, errs.New(errs.InvalidInput, "not_directory", "列举路径必须是目录")
	}
	result := make([]sourcecontract.Info, 0)
	var visit func(string) error
	visit = func(directory string) error {
		if err := contextError(ctx); err != nil {
			return err
		}
		file, err := m.root.Open(filepath.FromSlash(directory))
		if err != nil {
			return fileError(ctx, err, errs.SideEffectNone)
		}
		defer file.Close()
		stat, err := file.Stat()
		if err != nil {
			return fileError(ctx, err, errs.SideEffectNone)
		}
		if !stat.IsDir() {
			return errs.New(errs.InvalidInput, "not_directory", "列举路径必须是目录")
		}
		entries, err := file.ReadDir(-1)
		if err != nil {
			return fileError(ctx, err, errs.SideEffectNone)
		}
		for _, entry := range entries {
			child := path.Join(directory, entry.Name())
			childInfo, err := m.Stat(ctx, child)
			if err != nil {
				return err
			}
			result = append(result, childInfo)
			if opt.Recursive && childInfo.IsDir {
				if err := visit(child); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := visit(relative); err != nil {
		return nil, err
	}
	return result, nil
}

func (m *Module) Open(ctx context.Context, input string) (io.ReadCloser, sourcecontract.Info, error) {
	file, info, err := m.openFile(ctx, input)
	if err != nil {
		return nil, sourcecontract.Info{}, err
	}
	return file, info, nil
}

func (m *Module) openFile(ctx context.Context, input string) (*os.File, sourcecontract.Info, error) {
	if err := contextError(ctx); err != nil {
		return nil, sourcecontract.Info{}, err
	}
	relative, err := m.normalizePath(input)
	if err != nil {
		return nil, sourcecontract.Info{}, err
	}
	stat, err := m.root.Stat(filepath.FromSlash(relative))
	if err != nil {
		return nil, sourcecontract.Info{}, fileError(ctx, err, errs.SideEffectNone)
	}
	if !stat.Mode().IsRegular() {
		return nil, sourcecontract.Info{}, errs.New(errs.InvalidInput, "not_regular_file", "读取路径必须是普通文件")
	}
	file, err := m.root.Open(filepath.FromSlash(relative))
	if err != nil {
		return nil, sourcecontract.Info{}, fileError(ctx, err, errs.SideEffectNone)
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, sourcecontract.Info{}, fileError(ctx, err, errs.SideEffectNone)
	}
	if !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, sourcecontract.Info{}, errs.New(errs.InvalidInput, "not_regular_file", "读取路径必须是普通文件")
	}
	if err := contextError(ctx); err != nil {
		_ = file.Close()
		return nil, sourcecontract.Info{}, err
	}
	return file, sourcecontract.Info{
		Path: relative, Size: info.Size(), Mode: info.Mode(), ModTime: info.ModTime(),
		Revision: metadataRevision(info),
	}, nil
}

func (m *Module) Write(ctx context.Context, input string, reader io.Reader, ifRevision string) (sourcecontract.Info, error) {
	if err := contextError(ctx); err != nil {
		return sourcecontract.Info{}, err
	}
	relative, err := m.normalizePath(input)
	if err != nil {
		return sourcecontract.Info{}, err
	}
	if relative == "." {
		return sourcecontract.Info{}, errs.New(errs.InvalidInput, "not_file", "写入路径必须指向文件")
	}
	data, err := readWriteContent(ctx, reader)
	if err != nil {
		return sourcecontract.Info{}, err
	}

	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	current, exists, err := m.checkWriteRevision(ctx, relative, ifRevision)
	if err != nil {
		return sourcecontract.Info{}, err
	}
	return m.commitWrite(ctx, relative, bytes.NewReader(data), int64(len(data)), ifRevision, current, exists)
}

func readWriteContent(ctx context.Context, reader io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(reader, maxWriteBytes+1))
	if err != nil {
		return nil, fileError(ctx, err, errs.SideEffectNone)
	}
	if int64(len(data)) > maxWriteBytes {
		return nil, errs.New(errs.InvalidInput, "too_large", "文本写入超过 1 MiB 限制")
	}
	if !utf8.Valid(data) {
		return nil, errs.New(errs.InvalidInput, "invalid_utf8", "本机文件操作只接受有效 UTF-8 文本")
	}
	if err := contextError(ctx); err != nil {
		return nil, err
	}
	return data, nil
}

func (m *Module) checkWriteRevision(ctx context.Context, relative, ifRevision string) (sourcecontract.Info, bool, error) {
	current, exists, err := m.currentForWrite(ctx, relative)
	if err != nil {
		return sourcecontract.Info{}, false, err
	}
	if exists != (ifRevision != "") || exists && current.Revision != ifRevision {
		return sourcecontract.Info{}, false, conflict()
	}
	return current, exists, nil
}

func (m *Module) commitWrite(ctx context.Context, relative string, data io.Reader, size int64, ifRevision string, current sourcecontract.Info, exists bool) (sourcecontract.Info, error) {
	permission := fs.FileMode(0o600)
	if exists {
		permission = current.Mode.Perm()
	}
	if err := contextError(ctx); err != nil {
		return sourcecontract.Info{}, err
	}
	temp, err := m.createTemp(filepath.ToSlash(path.Dir(relative)))
	if err != nil {
		return sourcecontract.Info{}, fileError(ctx, err, errs.SideEffectNone)
	}
	committed := false
	defer func() {
		if !committed {
			_ = m.root.Remove(filepath.FromSlash(temp.name))
		}
	}()
	if err := writeTemp(ctx, temp.file, data, size, permission); err != nil {
		return sourcecontract.Info{}, err
	}
	if _, _, err := m.checkWriteRevision(ctx, relative, ifRevision); err != nil {
		return sourcecontract.Info{}, err
	}
	if err := contextError(ctx); err != nil {
		return sourcecontract.Info{}, err
	}
	if err := m.root.Rename(filepath.FromSlash(temp.name), filepath.FromSlash(relative)); err != nil {
		return sourcecontract.Info{}, fileError(ctx, err, errs.SideEffectNone)
	}
	committed = true
	result, err := m.Stat(ctx, relative)
	if err != nil {
		outcome := errs.Wrap(err, errs.UnknownOutcome, "write_committed_info_failed", "文件已替换，但无法确认写入后的版本")
		outcome.SideEffect = errs.SideEffectDone
		return sourcecontract.Info{}, outcome
	}
	return result, nil
}

func writeTemp(ctx context.Context, file *os.File, data io.Reader, size int64, permission fs.FileMode) error {
	if err := file.Chmod(permission); err != nil {
		_ = file.Close()
		return fileError(ctx, err, errs.SideEffectNone)
	}
	if _, err := io.CopyN(file, contextReader{ctx: ctx, r: data}, size); err != nil {
		_ = file.Close()
		return fileError(ctx, err, errs.SideEffectNone)
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return fileError(ctx, err, errs.SideEffectNone)
	}
	if err := file.Close(); err != nil {
		return fileError(ctx, err, errs.SideEffectNone)
	}
	return nil
}

type tempFile struct {
	name string
	file *os.File
}

func (m *Module) createTemp(parent string) (tempFile, error) {
	for attempt := 0; attempt < 3; attempt++ {
		var nameBytes [12]byte
		if _, err := rand.Read(nameBytes[:]); err != nil {
			return tempFile{}, err
		}
		name := path.Join(parent, ".unimi-write-"+fmt.Sprintf("%x", nameBytes[:]))
		file, err := m.root.OpenFile(filepath.FromSlash(name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			return tempFile{name: name, file: file}, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return tempFile{}, err
		}
	}
	return tempFile{}, errors.New("temporary file name collision")
}

func (m *Module) currentForWrite(ctx context.Context, relative string) (sourcecontract.Info, bool, error) {
	info, err := m.root.Lstat(filepath.FromSlash(relative))
	if errors.Is(err, fs.ErrNotExist) {
		return sourcecontract.Info{}, false, nil
	}
	if err != nil {
		return sourcecontract.Info{}, false, fileError(ctx, err, errs.SideEffectNone)
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		if _, err := m.root.Stat(filepath.FromSlash(relative)); err != nil {
			return sourcecontract.Info{}, false, fileError(ctx, err, errs.SideEffectNone)
		}
		return sourcecontract.Info{}, false, errs.New(errs.InvalidInput, "symlink_write_unsupported", "fs.write 不接受符号链接路径")
	}
	if !info.Mode().IsRegular() {
		return sourcecontract.Info{}, false, errs.New(errs.InvalidInput, "not_regular_file", "写入路径必须是普通文件")
	}
	result, err := m.info(relative, info)
	return result, true, err
}

func (m *Module) Watch(context.Context, string) (<-chan sourcecontract.Change, error) {
	return nil, errs.New(errs.Unavailable, "watch_unsupported", "本机文件观察尚未实现")
}
