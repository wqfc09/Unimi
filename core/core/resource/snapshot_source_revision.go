package resource

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/roles/snapshot"
)

func (s *Snapshots) readVerifiedLocation(ctx context.Context, plan snapshotPlan, target snapshotPlacement, info snapshot.SnapInfo) (snapshot.VerifyResult, string, error) {
	store := s.stores[target.Provider]
	result, err := store.Verify(ctx, plan.Workspace, plan.Snapshot)
	if err != nil {
		return result, "", err
	}
	if !result.OK {
		return result, "", errs.New(errs.Precondition, "snapshot_verification_failed", "存放位置未通过快照内容校验")
	}

	newSeed := plan.Operation == "snapshot.create" && plan.ExpectedSourceRevision != "" && target == plan.Targets[0]
	if !newSeed {
		if plan.Operation != "snapshot.verify" {
			return result, "", nil
		}
		eligible, err := s.legacySeedEvidence(ctx, plan, target, info)
		if err != nil || !eligible {
			return result, "", err
		}
	}
	restore, ok := store.(snapshot.ImmutableRestorer)
	if !ok && !newSeed {
		return result, "", nil
	}
	if !ok {
		return result, "", snapshotUnknown("snapshot_source_revision_unconfirmed")
	}
	revision, err := s.restoredSourceRevision(ctx, restore, plan.Workspace, info.NativeID)
	if err != nil {
		if newSeed {
			unknown := snapshotUnknown("snapshot_source_revision_unconfirmed")
			unknown.Cause = err
			err = unknown
		}
		return result, "", err
	}
	if newSeed && revision != plan.ExpectedSourceRevision {
		mismatch := errs.New(errs.Conflict, "snapshot_source_revision_mismatch", "固定备份内容与创建时读取的源版本不一致")
		mismatch.SideEffect = errs.SideEffectDone
		return result, "", mismatch
	}
	return result, revision, nil
}

func (s *Snapshots) restoredSourceRevision(ctx context.Context, store snapshot.ImmutableRestorer, ws, nativeID string) (_ string, retErr error) {
	dir, err := os.MkdirTemp(s.resources.home, "snapshot-check-")
	if err != nil {
		return "", errs.Wrap(err, errs.Unavailable, "snapshot_verification_directory_unavailable", "无法创建私有快照核验目录")
	}
	defer func() {
		err := os.RemoveAll(dir)
		if errors.Is(err, fs.ErrPermission) {
			// 恢复可能保留目录的只读权限。这里只修改尚未清理的私有临时目录。
			walkErr := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
				if err == nil && entry.IsDir() {
					return os.Chmod(path, 0700)
				}
				return err
			})
			err = errors.Join(walkErr, os.RemoveAll(dir))
		}
		if err != nil {
			retErr = errors.Join(retErr, errs.Wrap(err, errs.Unavailable, "snapshot_verification_cleanup_failed", "无法清理私有快照核验目录"))
		}
	}()
	tree := filepath.Join(dir, "tree")
	if err := store.RestoreNative(ctx, ws, nativeID, tree); err != nil {
		return "", err
	}
	return sourceTreeRevision(ctx, tree)
}

// 旧版只认原创建任务成功登记的首个位置及原生回执。当前位置的索引不单独作为历史证据。
func (s *Snapshots) legacySeedEvidence(ctx context.Context, plan snapshotPlan, target snapshotPlacement, info snapshot.SnapInfo) (bool, error) {
	original, err := s.unboundCreation(ctx, plan.Workspace, plan.Snapshot)
	if err != nil {
		return false, err
	}
	if original.plan.ExpectedSourceRevision != "" {
		return false, errs.New(errs.Precondition, "snapshot_source_unconfirmed", "快照待原创建任务确认源版本")
	}
	if !original.successful || len(original.plan.Targets) == 0 || original.plan.Targets[0] != target {
		return false, nil
	}
	var receipt struct {
		Op    ids.OpID       `json:"op"`
		Data  SnapshotRecord `json:"data"`
		Error *errs.Error    `json:"error"`
	}
	if json.Unmarshal(original.result, &receipt) != nil || receipt.Error != nil || receipt.Op != original.op ||
		receipt.Data.Workspace != plan.Workspace || receipt.Data.Snapshot != plan.Snapshot {
		return false, nil
	}
	for _, location := range receipt.Data.Locations {
		if location.Location == target.Location && location.State == "verified" && location.NativeID != nil {
			if *location.NativeID != info.NativeID {
				return false, errs.New(errs.Conflict, "snapshot_historical_receipt_mismatch", "当前存放位置的原生编号与原创建回执不一致")
			}
			return true, nil
		}
	}
	return false, nil
}

type snapshotCreation struct {
	op         ids.OpID
	plan       snapshotPlan
	result     json.RawMessage
	successful bool
}

func (s *Snapshots) unboundCreation(ctx context.Context, ws, id string) (snapshotCreation, error) {
	var original snapshotCreation
	var intent, result []byte
	var workState, attemptState string
	err := s.resources.state.DB().QueryRowContext(ctx, `SELECT w.op,w.state,a.state,a.intent,a.result
		FROM res_snapshot s JOIN work w ON w.op=s.created_op AND w.workspace=s.workspace AND w.name='snapshot.create'
		JOIN work_attempt a ON a.work=w.id AND a.kind='snapshot.plan'
		WHERE s.workspace=? AND s.id=? AND s.source_revision IS NULL
		AND (SELECT count(*) FROM work_attempt WHERE work=w.id AND kind='snapshot.plan')=1`, ws, id).
		Scan(&original.op, &workState, &attemptState, &intent, &result)
	if errors.Is(err, sql.ErrNoRows) {
		return snapshotCreation{}, nil
	}
	if err != nil {
		return snapshotCreation{}, err
	}
	if json.Unmarshal(intent, &original.plan) != nil || original.plan.Operation != "snapshot.create" || original.plan.Workspace != ws || original.plan.Snapshot != id {
		return snapshotCreation{}, nil
	}
	original.successful = workState == "succeeded" && attemptState == "succeeded"
	original.result = result
	return original, nil
}

func (s *Snapshots) confirmLocation(ctx context.Context, plan snapshotPlan, target snapshotPlacement, info snapshot.SnapInfo, work ids.WorkID, revision string) error {
	return s.resources.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if revision != "" {
			update, err := tx.ExecContext(ctx, `UPDATE res_snapshot SET source_revision=?
				WHERE workspace=? AND id=? AND (source_revision IS NULL OR source_revision=?)
				AND EXISTS (SELECT 1 FROM res_workspace WHERE id=? AND authority_node=? AND authority_state='online' AND kind='plain' AND source_kind='local' AND state='active')
				AND (?='' OR EXISTS (SELECT 1 FROM res_snapshot_location WHERE workspace=? AND snapshot=? AND location=? AND native_id=?))`,
				revision, plan.Workspace, plan.Snapshot, revision, plan.Workspace, s.resources.node,
				plan.ExpectedSourceRevision, plan.Workspace, plan.Snapshot, target.Location, info.NativeID)
			if err != nil {
				return err
			}
			n, err := update.RowsAffected()
			if err != nil {
				return err
			}
			if n != 1 {
				return errs.New(errs.Conflict, "snapshot_source_revision_conflict", "快照源版本或工作区权威在核验期间已改变")
			}
		}
		return s.locationState(ctx, plan.Workspace, plan.Snapshot, target.Location, "verified", work, &info, "")
	})
}
