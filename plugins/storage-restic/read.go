package restic

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"path"
	"strings"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/roles/snapshot"
)

// ReadFile 使用 ls 的同一原生快照元数据与 dump 流，不跟随符号链接。
func (s *Store) ReadFile(ctx context.Context, ws, id, filePath string) (io.ReadCloser, snapshot.Info, error) {
	if s.Access() != "direct" {
		return nil, snapshot.Info{}, errs.New(errs.Unavailable, "restore_only_location", "此位置仅支持整体恢复")
	}
	if filePath == "" || strings.ContainsAny(filePath, "\x00\\") || strings.HasPrefix(filePath, "/") {
		return nil, snapshot.Info{}, errs.New(errs.InvalidInput, "relative_snapshot_path_required", "快照文件路径必须为相对路径")
	}
	clean := path.Clean(filePath)
	if clean == ".." || strings.HasPrefix(clean, "../") || clean == "." {
		return nil, snapshot.Info{}, errs.New(errs.InvalidInput, "invalid_snapshot_file_path", "快照文件路径必须位于快照根目录内")
	}
	info, err := s.Observe(ctx, ws, id)
	if err != nil {
		return nil, snapshot.Info{}, err
	}
	native := snapshotNativeID(info.NativeID)
	data, err := s.run(ctx, ws, nil, "", false, "ls", "--json", "--no-lock", native, "/"+clean)
	if err != nil {
		return nil, snapshot.Info{}, err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	var found *snapshot.Info
	for decoder.More() {
		var node struct {
			StructType string    `json:"struct_type"`
			Type       string    `json:"type"`
			Path       string    `json:"path"`
			Size       int64     `json:"size"`
			Mode       uint32    `json:"mode"`
			ModTime    time.Time `json:"mtime"`
		}
		if decoder.Decode(&node) != nil {
			return nil, snapshot.Info{}, invalidJSON()
		}
		if node.StructType != "node" || node.Path != "/"+clean {
			continue
		}
		if node.Type != "file" {
			return nil, snapshot.Info{}, errs.New(errs.InvalidInput, "regular_file_required", "ReadFile 只读取普通文件，不跟随符号链接")
		}
		found = &snapshot.Info{Path: clean, Size: node.Size, Mode: fs.FileMode(node.Mode) & fs.ModePerm, ModTime: node.ModTime, Revision: info.NativeID + ":" + clean}
	}
	if found == nil {
		return nil, snapshot.Info{}, errs.New(errs.NotFound, "snapshot_file_not_found", "快照中没有该文件")
	}
	cmd, cleanup, err := s.command(ctx, ws, nil, "", "dump", "--no-lock", native, "/"+clean)
	if err != nil {
		return nil, snapshot.Info{}, err
	}
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		cleanup()
		return nil, snapshot.Info{}, errs.New(errs.Internal, "dump_pipe_failed", "无法创建快照文件读取管道")
	}
	if err := cmd.Start(); err != nil {
		_ = pipe.Close()
		cleanup()
		return nil, snapshot.Info{}, commandError(ctx, err, false)
	}
	return &dumpReader{pipe: pipe, cmd: cmd, cleanup: cleanup, ctx: ctx}, *found, nil
}

// Verify 核实目标存在后完整读取仓库数据；不会用仅有索引的检查冒充内容校验。
func (s *Store) Verify(ctx context.Context, ws, id string) (snapshot.VerifyResult, error) {
	if _, err := s.Observe(ctx, ws, id); err != nil {
		return snapshot.VerifyResult{}, err
	}
	_, err := s.run(ctx, ws, nil, "", false, "check", "--read-data", "--no-lock")
	if err != nil {
		return snapshot.VerifyResult{OK: false, Issues: []string{"仓库完整数据校验未成功"}}, err
	}
	return snapshot.VerifyResult{OK: true}, nil
}
