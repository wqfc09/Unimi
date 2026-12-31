package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/contract/roles/snapshot"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/framing/httpjson"
)

type restoreFileInput struct {
	Action    string `json:"action"`
	Workspace string `json:"workspace"`
	Snapshot  string `json:"snapshot"`
	NativeID  string `json:"native_id"`
	Path      string `json:"path"`
	Node      string `json:"node"`
	Target    string `json:"target"`
	Directory string `json:"directory"`
	Size      *int64 `json:"size"`
	Confirmed bool   `json:"confirmed"`
}

func (c *clientFace) restoreFile(w http.ResponseWriter, r *http.Request) {
	ctx, ok := c.workspaceOwner(w, r, op.RiskRead)
	if !ok {
		return
	}
	var in restoreFileInput
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, httpjson.MaxRequestBytes))
	decoder.DisallowUnknownFields()
	if media, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";"); strings.TrimSpace(media) != "application/json" || decoder.Decode(&in) != nil || decoder.Decode(new(any)) != io.EOF {
		httpjson.WriteTransportError(w, http.StatusBadRequest, errs.New(errs.InvalidInput, "invalid_restore_request", "需要有效的恢复请求"))
		return
	}
	if in.Action == "restore" {
		ctx, ok = c.workspaceOwner(w, r, op.RiskWrite)
		if !ok {
			return
		}
	}
	if in.Node == "" || in.Target == "" {
		httpjson.WriteResult(w, op.Result{Err: errs.New(errs.InvalidInput, "restore_target_required", "请选择目标节点和工作区")}, httpjson.StatusAlwaysOK)
		return
	}
	if in.Node != c.node {
		args, err := json.Marshal(in)
		if err != nil {
			httpjson.WriteResult(w, op.Result{Err: errs.Normalize(err)}, httpjson.StatusAlwaysOK)
			return
		}
		result := c.callTarget(ctx, in.Node, op.Request{Name: restoreOperation, Args: args})
		httpjson.WriteResult(w, result, httpjson.StatusAlwaysOK)
		return
	}
	// 未同步到本机的源工作区只允许本人节点级读取，仓库由 restic 配置精确绑定。
	if in.Action == "restore" {
		if err := c.restore.policy.Check(ctx, authz.Request{Node: c.node, Operation: "fs.write", Risk: op.RiskWrite, Resources: []string{in.Target}}); err != nil {
			httpjson.WriteResult(w, op.Result{Err: errs.Normalize(err)}, httpjson.StatusAlwaysOK)
			return
		}
	}
	data, err := c.restore.run(ctx, c.node, in)
	httpjson.WriteResult(w, op.Result{Data: data, Err: errs.Normalize(err)}, httpjson.StatusAlwaysOK)
}

func (s *workspaceRestore) run(ctx context.Context, node string, in restoreFileInput) (any, error) {
	if s == nil || s.store == nil {
		return nil, errs.New(errs.Unavailable, "direct_repository_required", "此节点没有可单独取件的 restic 仓库")
	}
	// 原工作区可在离线节点。仅从当前节点独立配置的仓库核实版本。
	if in.Action == "list" {
		versions, err := s.store.List(ctx, in.Workspace)
		if err != nil {
			return nil, err
		}
		return map[string]any{"node": node, "location": s.store.Location(), "versions": versions}, nil
	}
	validDirectory := filepath.IsLocal(in.Directory) && filepath.Base(in.Directory) == in.Directory && in.Directory != "." && !strings.ContainsAny(in.Directory, "\\\x00")
	validFile := in.NativeID != "" && fs.ValidPath(in.Path) && in.Path != "."
	if (in.Action != "inspect" && in.Action != "restore") || in.Node != node || in.Target == "" || in.Workspace == in.Target || !validDirectory || !validFile {
		return nil, errs.New(errs.InvalidInput, "invalid_restore_target", "请选择本节点的另一工作区、新目录名及备份文件相对路径")
	}
	target, err := s.resources.Resolve(ctx, ".", in.Target)
	if err != nil {
		return nil, err
	}
	dst := filepath.Join(target.NativePath, in.Directory)
	if _, err := os.Lstat(dst); !errors.Is(err, os.ErrNotExist) {
		return nil, errs.New(errs.Conflict, "restore_directory_unavailable", "请使用不存在的新目录名")
	}
	free, err := restoreAvailableSpace(target.NativePath)
	if err != nil {
		return nil, errs.Wrap(err, errs.Unavailable, "space_unknown", "无法核实目标可用空间")
	}
	revision := in.NativeID + ":" + in.Path
	if in.Action == "inspect" {
		file, err := s.store.StatFile(ctx, in.Workspace, in.Snapshot, in.Path)
		if err != nil {
			return nil, err
		}
		if file.Revision != revision {
			return nil, errs.New(errs.Conflict, "snapshot_file_changed", "备份版本已变化，请重新选择")
		}
		return map[string]any{"size": file.Size, "available": free}, nil
	}
	if !in.Confirmed || in.Size == nil || *in.Size < 0 {
		return nil, errs.New(errs.Precondition, "restore_confirmation_required", "请核实文件大小和目标后确认恢复")
	}
	if uint64(*in.Size) > free {
		return nil, errs.New(errs.Precondition, "restore_space_insufficient", "目标空间不足")
	}
	if err := os.Mkdir(dst, 0700); err != nil {
		return nil, errs.Wrap(err, errs.Conflict, "restore_directory_unavailable", "无法新建目标目录")
	}
	filename := filepath.Join(dst, path.Base(in.Path))
	if err := s.copyFile(ctx, in, revision, filename); err != nil {
		if removeErr := os.Remove(dst); removeErr != nil {
			failure := errs.Wrap(err, errs.UnknownOutcome, "restore_cleanup_failed", "恢复中断，目标可能有残留，请检查新目录")
			failure.SideEffect = errs.SideEffectPossible
			return nil, failure
		}
		return nil, err
	}
	return map[string]any{"node": node, "target": in.Target, "path": in.Directory + "/" + path.Base(in.Path), "size": *in.Size, "revision": revision}, nil
}

func (s *workspaceRestore) copyFile(ctx context.Context, in restoreFileInput, revision, filename string) error {
	reader, file, err := s.store.ReadFileAt(ctx, in.Workspace, in.Snapshot, in.Path, &snapshot.Info{Revision: revision, Size: *in.Size})
	if err != nil {
		return err
	}
	defer reader.Close()
	// 新目录内只发布读到 EOF 且大小相符的文件。restic 会在 EOF 时核对进程退出状态。
	output, err := os.CreateTemp(filepath.Dir(filename), ".unimi-restore-*")
	if err != nil {
		return err
	}
	defer os.Remove(output.Name())
	n, copyErr := io.Copy(output, reader)
	closeErr := output.Close()
	if copyErr != nil || closeErr != nil || n != file.Size || ctx.Err() != nil {
		return errs.Wrap(errors.Join(copyErr, closeErr, ctx.Err()), errs.Unavailable, "restore_incomplete", "文件未完整恢复，读取或写入失败")
	}
	if err := os.Link(output.Name(), filename); err != nil {
		return errs.Wrap(err, errs.Conflict, "restore_publish_failed", "无法在新目录发布副本，请检查文件系统及同名文件")
	}
	return nil
}
