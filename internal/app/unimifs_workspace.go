package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path"
	"sort"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/contract/roles/source"
	"github.com/wqfc09/unimi/internal/unimifs/dirbridge"
	files "github.com/wqfc09/unimi/plugins/filesystem-files"
	"github.com/wqfc09/unimi/unimifs"
	"github.com/wqfc09/unimi/unimifs/sshfs"
)

// NodeDirectory 只保留目标，不缓存授权。每次调用由目标节点复核工作区委托。
type NodeDirectory struct{ Home, Node, Workspace string }

var _ unimifs.Directory = NodeDirectory{}

func (d NodeDirectory) call(ctx context.Context, operation string, args any) (any, error) {
	if kind, _, err := ids.Parse(d.Workspace); err != nil || kind != ids.KindWorkspace || d.Node == "" {
		return nil, errors.New("须指定节点与工作区")
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	r, err := CallNode(ctx, d.Home, d.Node, op.Request{Name: operation, Args: raw})
	if err != nil {
		return nil, err
	}
	if r.Err != nil {
		switch r.Err.Code {
		case errs.NotFound:
			return nil, os.ErrNotExist
		case errs.PermissionDenied:
			return nil, os.ErrPermission
		}
		return nil, r.Err
	}
	return r.Data, nil
}

func (d NodeDirectory) metadata(ctx context.Context, name string) (source.Info, error) {
	var info source.Info
	if name != "." {
		if err := unimifs.CheckPath(name); err != nil {
			return info, err
		}
	}
	data, err := d.call(ctx, "fs.stat", map[string]string{"workspace": d.Workspace, "path": name})
	if err != nil {
		return info, err
	}
	if !decodeWorkspaceData(data, &info) || info.Revision == "" || info.Size < 0 {
		return info, errors.New("工作区元数据无效")
	}
	if !info.IsDir && !info.Mode.IsRegular() {
		return info, os.ErrPermission
	}
	return info, nil
}

func workspaceEntry(name string, info source.Info) unimifs.Entry {
	if info.IsDir {
		info.Size = 0
	}
	return unimifs.Entry{Name: path.Base(name), IsDir: info.IsDir, Size: info.Size, ModTime: info.ModTime}
}

func (d NodeDirectory) Stat(ctx context.Context, name string) (unimifs.Entry, error) {
	info, err := d.metadata(ctx, name)
	if err != nil {
		return unimifs.Entry{}, err
	}
	return workspaceEntry(name, info), nil
}

func (d NodeDirectory) List(ctx context.Context, name string) ([]unimifs.Entry, error) {
	info, err := d.metadata(ctx, name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir {
		return nil, errors.New("工作区路径不是目录")
	}
	data, err := d.call(ctx, "fs.list", map[string]string{"workspace": d.Workspace, "path": name})
	if err != nil {
		return nil, err
	}
	var items []source.Info
	if !decodeWorkspaceData(data, &items) {
		return nil, errors.New("工作区目录无效")
	}
	out := make([]unimifs.Entry, 0, len(items))
	for _, item := range items {
		if item.Size < 0 || unimifs.CheckPath(path.Base(item.Path)) != nil {
			return nil, errors.New("工作区目录项无效")
		}
		if item.IsDir || item.Mode.IsRegular() {
			out = append(out, workspaceEntry(item.Path, item))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (d NodeDirectory) ReadRange(ctx context.Context, name string, offset, length int64) ([]byte, bool, error) {
	if err := unimifs.CheckRange(offset, length); err != nil {
		return nil, false, err
	}
	r, err := d.open(ctx, name)
	if err != nil {
		return nil, false, err
	}
	return r.read(offset, length)
}

// Get 在一次打开的版本内逐块落盘，只有完整收齐后才发布目标。
func (d NodeDirectory) Get(ctx context.Context, name string, root *os.Root, local string) error {
	r, err := d.open(ctx, name)
	if err != nil {
		return err
	}
	return unimifs.ReceiveNew(ctx, root, local, r.info.Size, func(w io.Writer) error {
		for offset := int64(0); offset < r.info.Size; offset += files.TransferChunk {
			block, err := r.block(offset)
			if err != nil {
				return err
			}
			if _, err := w.Write(block); err != nil {
				return err
			}
		}
		return nil
	})
}

// 同一 SFTP 句柄的所有分块均携带打开时取得的版本，源端在每次操作时校验。
type nodeReader struct {
	ctx  context.Context
	dir  NodeDirectory
	name string
	info source.Info
}

func (d NodeDirectory) open(ctx context.Context, name string) (*nodeReader, error) {
	info, err := d.metadata(ctx, name)
	if err != nil {
		return nil, err
	}
	if info.IsDir || info.Size > unimifs.MaxFileBytes {
		return nil, os.ErrPermission
	}
	return &nodeReader{ctx, d, name, info}, nil
}
func (d NodeDirectory) OpenReader(ctx context.Context, name string) (io.ReaderAt, error) {
	return d.open(ctx, name)
}
func (r *nodeReader) ReadAt(buf []byte, off int64) (int, error) {
	if err := unimifs.CheckRange(off, int64(len(buf))); err != nil {
		return 0, err
	}
	data, _, err := r.read(off, int64(len(buf)))
	if err != nil {
		return 0, err
	}
	n := copy(buf, data)
	if n < len(buf) {
		return n, io.EOF
	}
	return n, nil
}
func (r *nodeReader) read(offset, length int64) ([]byte, bool, error) {
	info := r.info
	if offset >= info.Size {
		return []byte{}, true, nil
	}
	end := min(info.Size, offset+length)
	out := make([]byte, 0, end-offset)
	for offset < end {
		buf, err := r.block(offset)
		if err != nil {
			return nil, false, err
		}
		n := min(end-offset, int64(len(buf)))
		out = append(out, buf[:n]...)
		offset += n
	}
	return out, end == info.Size, nil
}

func (r *nodeReader) block(offset int64) ([]byte, error) {
	data, err := r.dir.call(r.ctx, "fs.transfer_read", files.TransferReadInput{Workspace: r.dir.Workspace, Path: r.name, Offset: offset, Revision: r.info.Revision})
	if err != nil {
		return nil, err
	}
	var block files.TransferBlock
	if !decodeWorkspaceData(data, &block) || block.Size != r.info.Size || block.Revision != r.info.Revision {
		return nil, errors.New("工作区源版本已变化")
	}
	buf, err := base64.StdEncoding.DecodeString(block.Data)
	if err != nil || int64(len(buf)) != min(files.TransferChunk, r.info.Size-offset) {
		return nil, io.ErrUnexpectedEOF
	}
	return buf, nil
}

// Mount 在消费端通过进程内 SFTP 桥读取授权工作区，撤权后停止挂载。
func (d NodeDirectory) Mount(ctx context.Context, binary, point string) *sshfs.Handle {
	return sshfs.Start(ctx, sshfs.Config{Binary: binary, Mountpoint: point, Source: d.Node + "/" + d.Workspace,
		Open:  func(ctx context.Context) (io.ReadWriteCloser, error) { return dirbridge.Open(ctx, d) },
		Check: func(ctx context.Context) error { _, err := d.Stat(ctx, "."); return err },
	})
}
