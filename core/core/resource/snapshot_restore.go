package resource

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/roles/snapshot"
)

type SnapshotRestoreInput struct {
	Workspace string `json:"workspace"`
	Snapshot  string `json:"snapshot"`
	Dst       string `json:"dst"`
}

type snapshotRestorePlan struct {
	Workspace   string `json:"workspace"`
	Snapshot    string `json:"snapshot"`
	Location    string `json:"location"`
	Provider    string `json:"provider"`
	Destination string `json:"destination"`
}

// Restore 只恢复到同一工作区内不存在或为空的目录。
func (s *Snapshots) Restore(ctx context.Context, in SnapshotRestoreInput, w host.WorkHandle) (SnapshotRecord, error) {
	if w == nil {
		return SnapshotRecord{}, snapshotWorkRequired()
	}
	if _, err := s.localWorkspace(ctx, in.Workspace); err != nil {
		return SnapshotRecord{}, err
	}
	if !filepath.IsAbs(in.Dst) {
		return SnapshotRecord{}, errs.New(errs.InvalidInput, "absolute_restore_target_required", "恢复目标必须是已解析的绝对路径")
	}
	resolved, err := s.resources.Resolve(ctx, in.Dst, in.Workspace)
	if err != nil {
		return SnapshotRecord{}, err
	}
	record, err := s.record(ctx, in.Workspace, in.Snapshot)
	if err != nil {
		return SnapshotRecord{}, err
	}
	var workWorkspace sql.NullString
	err = s.resources.state.DB().QueryRowContext(ctx, `SELECT workspace FROM work WHERE id=?`, w.ID()).Scan(&workWorkspace)
	if errors.Is(err, sql.ErrNoRows) {
		return SnapshotRecord{}, errs.New(errs.NotFound, "work_not_found", "快照恢复任务不存在")
	}
	if err != nil {
		return SnapshotRecord{}, err
	}
	if !workWorkspace.Valid || workWorkspace.String != in.Workspace {
		return SnapshotRecord{}, errs.New(errs.InvalidInput, "work_workspace_mismatch", "恢复 Work 必须绑定同一工作区")
	}
	placements, err := s.placements(ctx, in.Workspace)
	if err != nil {
		return SnapshotRecord{}, err
	}
	if len(placements) == 0 {
		return SnapshotRecord{}, errs.New(errs.Precondition, "snapshot_source_unavailable", "没有已配置的快照存放位置")
	}
	var source snapshot.Store
	var selected snapshotPlacement
	var unavailable error
	for _, placement := range placements {
		store := s.stores[placement.Provider]
		if _, err := observeStore(ctx, store, in.Workspace, in.Snapshot); err == nil {
			source, selected = store, placement
			break
		} else if errs.Normalize(err).Code != errs.NotFound && unavailable == nil {
			unavailable = err
		}
	}
	if source == nil {
		if unavailable != nil {
			return SnapshotRecord{}, unavailable
		}
		return SnapshotRecord{}, errs.New(errs.NotFound, "snapshot_source_unavailable", "已登记快照在所有配置位置均不可见")
	}
	if err := emptyRestoreTarget(resolved.NativePath); err != nil {
		return SnapshotRecord{}, err
	}
	plan := snapshotRestorePlan{Workspace: in.Workspace, Snapshot: in.Snapshot, Location: selected.Location, Provider: selected.Provider, Destination: resolved.NativePath}
	attempt, err := w.Intent("snapshot.restore", plan)
	if err != nil {
		return SnapshotRecord{}, err
	}
	err = source.Restore(ctx, in.Workspace, in.Snapshot, resolved.NativePath, w)
	var outcome any
	if err == nil {
		outcome = record
	}
	if outcomeErr := w.Outcome(attempt, outcome, err); outcomeErr != nil {
		return SnapshotRecord{}, snapshotPersistenceError(outcomeErr)
	}
	if err != nil {
		return SnapshotRecord{}, err
	}
	return record, nil
}

func emptyRestoreTarget(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return errs.Wrap(err, errs.Unavailable, "restore_target_unavailable", "无法检查恢复目标")
	}
	if !info.IsDir() {
		return errs.New(errs.Conflict, "dst_not_empty", "恢复目标必须不存在或为空目录")
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return errs.Wrap(err, errs.Unavailable, "restore_target_unavailable", "无法读取恢复目标目录")
	}
	if len(entries) != 0 {
		return errs.New(errs.Conflict, "dst_not_empty", "恢复目标必须不存在或为空目录")
	}
	return nil
}
