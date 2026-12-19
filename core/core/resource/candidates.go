package resource

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/wqfc09/unimi/core/contract/base"
	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/roles/replica"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/obs"
)

// SubmitInput 只接受已登记的私有 checkout，不接受宿主路径。
type SubmitInput struct {
	Workspace  string `json:"workspace" pattern:"^ws_[a-z0-9_]+$"`
	CheckoutID string `json:"checkout_id,omitempty" pattern:"^co_[0-9A-HJKMNP-TV-Z]{26}$"`
	ReplicaID  string `json:"replica_id,omitempty" pattern:"^rep_[0-9A-HJKMNP-TV-Z]{26}$"`
	Summary    string `json:"summary,omitempty" max:"4096"`
}

// CandidateRejectInput 是候选拒绝请求；Note 会持久化，便于后续交接。
type CandidateRejectInput struct {
	Workspace string `json:"workspace" pattern:"^ws_[a-z0-9_]+$"`
	Candidate string `json:"candidate" pattern:"^cand_[0-9A-HJKMNP-TV-Z]{26}$"`
	Note      string `json:"note" min:"1" max:"16384"`
}

// Submit 复制私有 checkout 为候选载荷，并在当前权威节点做最小三方判断。
// 该操作永远不写入 Workspace 源目录；冲突时把 base/candidate/current 三方引用
// 保存在候选记录中，等待后续显式合并实现。
func (m *Manager) Submit(ctx context.Context, in SubmitInput, w base.WorkHandle) (CandidateSummary, error) {
	if err := validateWorkspaceID(in.Workspace); err != nil {
		return CandidateSummary{}, err
	}
	if in.CheckoutID == "" && in.ReplicaID == "" {
		return CandidateSummary{}, errs.New(errs.InvalidInput, "candidate_source_required", "候选提交需要 checkout_id 或 replica_id")
	}
	if in.CheckoutID != "" {
		if err := validateCheckoutID(in.CheckoutID); err != nil {
			return CandidateSummary{}, err
		}
	}
	if in.ReplicaID != "" {
		if err := validateReplicaID(in.ReplicaID); err != nil {
			return CandidateSummary{}, err
		}
	}
	originKind, originRef, err := callerOrigin(ctx)
	if err != nil {
		return CandidateSummary{}, err
	}
	workspace, err := m.localPlainWorkspace(ctx, in.Workspace)
	if err != nil {
		return CandidateSummary{}, err
	}
	if in.CheckoutID == "" {
		return m.submitReplica(ctx, in, originKind, originRef, workspace, nil, w)
	}
	var checkout replicaCheckoutBinding
	err = m.state.DB().QueryRowContext(ctx, `SELECT workspace,snapshot,requester,method,coalesce(path,''),base_resource_version,base_source_revision,released_at FROM p_filesystem_checkout WHERE id=?`, in.CheckoutID).
		Scan(&checkout.workspace, &checkout.snapshot, &checkout.requester, &checkout.method, &checkout.path, &checkout.baseVersion, &checkout.baseSourceRevision, &checkout.released)
	if errors.Is(err, sql.ErrNoRows) {
		return CandidateSummary{}, errs.New(errs.NotFound, "checkout_not_found", "指定取件副本不存在")
	}
	if err != nil {
		return CandidateSummary{}, errs.Wrap(err, errs.Unavailable, "checkout_unavailable", "无法读取取件登记")
	}
	checkoutReplicaColumn, columnErr := tableColumnAvailable(ctx, m.state.DB(), "p_filesystem_checkout", "replica_id")
	if columnErr != nil {
		return CandidateSummary{}, errs.Wrap(columnErr, errs.Unavailable, "checkout_unavailable", "无法检查取件 Replica 字段")
	}
	if checkoutReplicaColumn {
		if replicaErr := m.state.DB().QueryRowContext(ctx, `SELECT replica_id FROM p_filesystem_checkout WHERE id=?`, in.CheckoutID).Scan(&checkout.replicaID); replicaErr != nil && !errors.Is(replicaErr, sql.ErrNoRows) {
			return CandidateSummary{}, errs.Wrap(replicaErr, errs.Unavailable, "checkout_unavailable", "无法读取取件 Replica 绑定")
		}
	}
	if checkout.workspace != in.Workspace {
		return CandidateSummary{}, errs.New(errs.Conflict, "checkout_workspace_mismatch", "取件副本属于另一个工作区")
	}
	if checkout.replicaID.Valid && checkout.replicaID.String != "" {
		if in.ReplicaID != "" && in.ReplicaID != checkout.replicaID.String {
			return CandidateSummary{}, errs.New(errs.Conflict, "checkout_replica_mismatch", "取件绑定的 Replica 与提交参数不一致")
		}
		return m.submitReplica(ctx, in, originKind, originRef, workspace, &checkout, w)
	}
	if in.ReplicaID != "" {
		return CandidateSummary{}, errs.New(errs.Conflict, "replica_checkout_unbound", "提交参数指定的 Replica 未绑定到取件副本")
	}
	if checkout.method != "restic_restore" || checkout.released.Valid {
		return CandidateSummary{}, errs.New(errs.Precondition, "checkout_not_submitable", "只有未释放且已确认恢复的取件副本可以提交")
	}
	if checkout.requester == "" {
		return CandidateSummary{}, errs.New(errs.Precondition, "checkout_requester_missing", "取件登记缺少请求者")
	}
	if originRef != checkout.requester {
		return CandidateSummary{}, errs.New(errs.PermissionDenied, "checkout_owner_required", "只能提交当前已认证主体建立的取件副本")
	}
	if err := validateOriginRef(originKind, originRef); err != nil {
		return CandidateSummary{}, err
	}
	if err := m.validateBaseSnapshot(ctx, in.Workspace, checkout.snapshot); err != nil {
		return CandidateSummary{}, err
	}
	var existingCandidate string
	if err := m.state.DB().QueryRowContext(ctx, `SELECT id FROM res_candidate WHERE checkout_id=?`, in.CheckoutID).Scan(&existingCandidate); err == nil {
		return m.candidateSummary(ctx, in.Workspace, existingCandidate)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return CandidateSummary{}, errs.Wrap(err, errs.Unavailable, "candidate_lookup_failed", "无法检查已有候选")
	}
	if !filepath.IsAbs(checkout.path) {
		return CandidateSummary{}, errs.New(errs.Unavailable, "checkout_path_invalid", "取件登记缺少受控本机路径")
	}
	checkoutRootInfo, checkoutRootStatErr := os.Lstat(m.checkoutRoot)
	if checkoutRootStatErr != nil || !checkoutRootInfo.IsDir() || checkoutRootInfo.Mode()&os.ModeSymlink != 0 || checkoutRootInfo.Mode().Perm()&0077 != 0 {
		if checkoutRootStatErr == nil {
			checkoutRootStatErr = errors.New("checkout root is not a directory")
		}
		return CandidateSummary{}, errs.Wrap(checkoutRootStatErr, errs.PermissionDenied, "checkout_root_untrusted", "取件根目录边界已改变")
	}
	checkoutRoot, rootErr := filepath.EvalSymlinks(m.checkoutRoot)
	checkoutReal, realErr := filepath.EvalSymlinks(checkout.path)
	if rootErr != nil || filepath.Clean(checkoutRoot) != filepath.Clean(m.checkoutRoot) || realErr != nil || filepath.Clean(checkoutReal) != filepath.Join(filepath.Clean(checkoutRoot), in.CheckoutID) {
		return CandidateSummary{}, errs.New(errs.PermissionDenied, "checkout_path_untrusted", "取件副本真实路径未通过受控边界检查")
	}
	overlaps, overlapErr := directoriesOverlap(m.candidateRoot, workspace.SourcePath)
	if overlapErr != nil {
		return CandidateSummary{}, errs.Wrap(overlapErr, errs.Unavailable, "candidate_artifact_unavailable", "无法确认候选载荷目录边界")
	}
	if overlaps {
		return CandidateSummary{}, errs.New(errs.PermissionDenied, "candidate_artifact_overlap", "候选载荷目录不能与工作区源目录交叠")
	}
	info, err := os.Lstat(checkout.path)
	if err != nil {
		return CandidateSummary{}, errs.Wrap(err, errs.Unavailable, "checkout_copy_unavailable", "取件副本当前不可访问")
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return CandidateSummary{}, errs.New(errs.Precondition, "checkout_copy_invalid", "取件副本必须是普通目录")
	}

	candidateID := string(ids.NewCandidate())
	artifact := filepath.Join(m.candidateRoot, candidateID)
	if info, statErr := os.Lstat(m.candidateRoot); statErr == nil && info.Mode()&os.ModeSymlink != 0 {
		return CandidateSummary{}, errs.New(errs.PermissionDenied, "candidate_artifact_root_symlink", "候选载荷目录不能是符号链接")
	} else if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return CandidateSummary{}, errs.Wrap(statErr, errs.Unavailable, "candidate_artifact_unavailable", "无法检查候选载荷目录")
	}
	if err := os.MkdirAll(m.candidateRoot, 0700); err != nil {
		return CandidateSummary{}, errs.Wrap(err, errs.Unavailable, "candidate_artifact_unavailable", "无法准备候选载荷目录")
	}
	if info, statErr := os.Lstat(m.candidateRoot); statErr != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		if statErr == nil {
			statErr = errors.New("candidate artifact root is not a directory")
		}
		return CandidateSummary{}, errs.Wrap(statErr, errs.PermissionDenied, "candidate_artifact_root_invalid", "候选载荷目录边界已改变")
	}
	if err := os.Chmod(m.candidateRoot, 0700); err != nil {
		return CandidateSummary{}, errs.Wrap(err, errs.Unavailable, "candidate_artifact_unavailable", "无法保护候选载荷目录")
	}
	plan := candidateSubmitPlan{Candidate: candidateID, Workspace: in.Workspace, BaseSnapshot: checkout.snapshot, CheckoutID: in.CheckoutID, Artifact: artifact}
	var attempt base.AttemptID
	if w != nil {
		attempt, err = w.Intent("candidate.submit", plan)
		if err != nil {
			return CandidateSummary{}, err
		}
	}
	tmp := artifact + ".tmp"
	_ = os.RemoveAll(tmp)
	err = copyCheckoutTree(ctx, checkout.path, tmp)
	if err == nil {
		err = os.Rename(tmp, artifact)
	}
	if err != nil {
		_ = os.RemoveAll(tmp)
		if w != nil {
			if outcomeErr := w.Outcome(attempt, nil, err); outcomeErr != nil {
				return CandidateSummary{}, errs.Wrap(outcomeErr, errs.UnknownOutcome, "candidate_outcome_unconfirmed", "候选载荷失败结果无法确认")
			}
		}
		return CandidateSummary{}, candidateArtifactError(err)
	}
	currentSourceRevision, sourceRevisionErr := m.SourceRevision(ctx, in.Workspace)
	if sourceRevisionErr != nil {
		_ = os.RemoveAll(artifact)
		if w != nil {
			if outcomeErr := w.Outcome(attempt, nil, sourceRevisionErr); outcomeErr != nil {
				return CandidateSummary{}, errs.Wrap(outcomeErr, errs.UnknownOutcome, "candidate_outcome_unconfirmed", "候选源核对结果无法确认")
			}
		}
		return CandidateSummary{}, sourceRevisionErr
	}

	now := time.Now().UTC().UnixMilli()
	provenance, _ := json.Marshal(map[string]any{
		"checkout_id":    in.CheckoutID,
		"requester":      checkout.requester,
		"origin_kind":    originKind,
		"origin_ref":     originRef,
		"authority_node": m.node,
		"submitted_at":   now,
	})
	createdOp := string(obs.Context(ctx).Op)
	state := "clean"
	candidateReplicaColumn, columnErr := tableColumnAvailable(ctx, m.state.DB(), "res_candidate", "replica_id")
	if columnErr != nil {
		return CandidateSummary{}, errs.Wrap(columnErr, errs.Unavailable, "candidate_unavailable", "无法检查候选 Replica 字段")
	}
	if err := m.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var released sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT released_at FROM p_filesystem_checkout WHERE id=?`, in.CheckoutID).Scan(&released); err != nil {
			return err
		}
		if released.Valid {
			return errs.New(errs.Conflict, "checkout_released", "取件副本在提交前已释放")
		}
		var currentSnapshot sql.NullString
		var currentVersion int64
		if err := tx.QueryRowContext(ctx, `SELECT latest_snapshot,version FROM res_workspace WHERE id=?`, in.Workspace).Scan(&currentSnapshot, &currentVersion); err != nil {
			return err
		}
		var peerCandidate string
		peerErr := tx.QueryRowContext(ctx, `SELECT id FROM res_candidate WHERE workspace=? AND base_snapshot=? AND state IN ('submitted','checking','clean','conflict') ORDER BY created_at,id LIMIT 1`, in.Workspace, checkout.snapshot).Scan(&peerCandidate)
		hasPeer := peerErr == nil
		if peerErr != nil && !errors.Is(peerErr, sql.ErrNoRows) {
			return peerErr
		}
		var conflictJSON []byte
		sourceChanged := !checkout.baseSourceRevision.Valid || checkout.baseSourceRevision.String != currentSourceRevision
		if hasPeer || !currentSnapshot.Valid || currentSnapshot.String != checkout.snapshot || !checkout.baseVersion.Valid || currentVersion != checkout.baseVersion.Int64 || sourceChanged {
			state = "conflict"
			var encodeErr error
			conflictJSON, encodeErr = json.Marshal(map[string]any{
				"base": map[string]any{
					"snapshot":         checkout.snapshot,
					"resource_version": nullableVersionString(checkout.baseVersion),
					"source_revision":  nullableNullString(checkout.baseSourceRevision),
				},
				"candidate": map[string]any{
					"checkout_id": in.CheckoutID,
					"artifact":    artifact,
				},
				"current": map[string]any{
					"snapshot":         nullableNullString(currentSnapshot),
					"resource_version": strconv.FormatInt(currentVersion, 10),
					"source_revision":  currentSourceRevision,
				},
			})
			if hasPeer {
				var refs map[string]any
				if err := json.Unmarshal(conflictJSON, &refs); err == nil {
					refs["current"] = map[string]any{"snapshot": nullableNullString(currentSnapshot), "resource_version": strconv.FormatInt(currentVersion, 10), "source_revision": currentSourceRevision, "candidate": peerCandidate}
					conflictJSON, _ = json.Marshal(refs)
				}
			}
			if encodeErr != nil {
				return errs.Wrap(encodeErr, errs.Internal, "candidate_conflict_encoding_failed", "无法记录候选冲突引用")
			}
		}
		var err error
		if checkout.replicaID.Valid && checkout.replicaID.String != "" && candidateReplicaColumn {
			_, err = tx.ExecContext(ctx, `INSERT INTO res_candidate(id,workspace,base_snapshot,origin_kind,origin_ref,payload_kind,payload_ref,summary,state,conflict,result_snapshot,created_op,created_at,checkout_id,base_resource_version,provenance,payload_artifact,replica_id) VALUES(?,?,?,?,?,'file_set',?,?,?, ?,NULL,?,?,?, ?,?,?,?)`, candidateID, in.Workspace, checkout.snapshot, originKind, originRef, artifact, nullIfEmpty(in.Summary), state, nullIfEmptyBytes(conflictJSON), createdOp, now, in.CheckoutID, nullableNullInt64(checkout.baseVersion), string(provenance), artifact, checkout.replicaID.String)
		} else {
			_, err = tx.ExecContext(ctx, `INSERT INTO res_candidate(id,workspace,base_snapshot,origin_kind,origin_ref,payload_kind,payload_ref,summary,state,conflict,result_snapshot,created_op,created_at,checkout_id,base_resource_version,provenance,payload_artifact) VALUES(?,?,?,?,?,'file_set',?,?,?, ?,NULL,?,?,?, ?,?,?)`, candidateID, in.Workspace, checkout.snapshot, originKind, originRef, artifact, nullIfEmpty(in.Summary), state, nullIfEmptyBytes(conflictJSON), createdOp, now, in.CheckoutID, nullableNullInt64(checkout.baseVersion), string(provenance), artifact)
		}
		if err != nil {
			return err
		}
		return m.emitVersion(ctx, event.CandidateStateChanged, candidateID, "1", map[string]any{"workspace": in.Workspace, "state": state, "base_snapshot": checkout.snapshot})
	}); err != nil {
		failure := errs.Normalize(err)
		var existingCandidate string
		if lookupErr := m.state.DB().QueryRowContext(ctx, `SELECT id FROM res_candidate WHERE checkout_id=?`, in.CheckoutID).Scan(&existingCandidate); lookupErr == nil {
			_ = os.RemoveAll(artifact)
			existing, summaryErr := m.candidateSummary(ctx, in.Workspace, existingCandidate)
			if summaryErr != nil {
				return CandidateSummary{}, summaryErr
			}
			if w != nil {
				if outcomeErr := w.Outcome(attempt, existing, nil); outcomeErr != nil {
					return CandidateSummary{}, errs.Wrap(outcomeErr, errs.UnknownOutcome, "candidate_outcome_unconfirmed", "候选已可能写入，但无法确认 Work 结果")
				}
			}
			return existing, nil
		}
		// A rejected transaction callback proves no candidate was committed, so
		// its private artifact can be removed. Commit/connection failures stay
		// retained because the database outcome may be uncertain.
		if failure != nil && (failure.Code == errs.InvalidInput || failure.Code == errs.NotFound || failure.Code == errs.PermissionDenied || failure.Code == errs.Conflict || failure.Code == errs.Precondition) {
			_ = os.RemoveAll(artifact)
		}
		if w != nil {
			if outcomeErr := w.Outcome(attempt, nil, err); outcomeErr != nil {
				return CandidateSummary{}, errs.Wrap(outcomeErr, errs.UnknownOutcome, "candidate_outcome_unconfirmed", "候选持久化结果无法确认")
			}
		}
		if failure != nil && (failure.Code == errs.Conflict || failure.Code == errs.Precondition || failure.Code == errs.NotFound || failure.Code == errs.InvalidInput || failure.Code == errs.PermissionDenied) {
			return CandidateSummary{}, failure
		}
		unknown := errs.Wrap(err, errs.UnknownOutcome, "candidate_persist_unknown", "候选持久化结果无法确认，载荷已保留待对账")
		unknown.SideEffect = errs.SideEffectPossible
		return CandidateSummary{}, unknown
	}
	receipt := CandidateSummary{ID: candidateID, BaseSnapshot: checkout.snapshot, OriginKind: originKind, PayloadKind: "file_set", State: state, CreatedAt: now}
	if w != nil {
		if outcomeErr := w.Outcome(attempt, receipt, nil); outcomeErr != nil {
			return CandidateSummary{}, errs.Wrap(outcomeErr, errs.UnknownOutcome, "candidate_outcome_unconfirmed", "候选已可能写入，但无法确认 Work 结果")
		}
	}
	return receipt, nil
}

// Reject 持久化用户说明，不修改候选载荷或源头文件。
func (m *Manager) Reject(ctx context.Context, in CandidateRejectInput) (CandidateSummary, error) {
	if err := validateWorkspaceID(in.Workspace); err != nil {
		return CandidateSummary{}, err
	}
	if err := validateCandidateID(in.Candidate); err != nil {
		return CandidateSummary{}, err
	}
	if strings.TrimSpace(in.Note) == "" {
		return CandidateSummary{}, errs.New(errs.InvalidInput, "candidate_reject_note_required", "拒绝候选必须留下说明")
	}
	var workspaceID, state, replicaID, originKind, originRef string
	err := m.state.DB().QueryRowContext(ctx, `SELECT workspace,state,coalesce(replica_id,''),coalesce(origin_kind,''),coalesce(origin_ref,'') FROM res_candidate WHERE id=?`, in.Candidate).Scan(&workspaceID, &state, &replicaID, &originKind, &originRef)
	if errors.Is(err, sql.ErrNoRows) {
		return CandidateSummary{}, errs.New(errs.NotFound, "candidate_not_found", "候选尚未登记")
	}
	if err != nil {
		return CandidateSummary{}, errs.Wrap(err, errs.Unavailable, "candidate_read_failed", "无法读取候选")
	}
	if in.Workspace != workspaceID {
		return CandidateSummary{}, errs.New(errs.Conflict, "candidate_workspace_mismatch", "候选属于另一个工作区")
	}
	if _, err := m.localPlainWorkspace(ctx, workspaceID); err != nil {
		return CandidateSummary{}, err
	}
	if replicaID != "" {
		callerKind, callerRef, callerErr := callerOrigin(ctx)
		if callerErr != nil {
			return CandidateSummary{}, callerErr
		}
		if callerKind != originKind || callerRef != originRef {
			return CandidateSummary{}, errs.New(errs.PermissionDenied, "candidate_replica_owner_required", "只能由 Replica 候选的当前 owner 执行拒绝与清理")
		}
	}
	if state == "rejected" {
		if err := m.cleanupReplica(ctx, replicaID, originRef); err != nil {
			return CandidateSummary{}, errs.Wrap(err, errs.UnknownOutcome, "replica_cleanup_pending", "候选已拒绝，但 Replica 目录尚待清理")
		}
		return m.candidateSummary(ctx, workspaceID, in.Candidate)
	}
	if state != "submitted" && state != "checking" && state != "clean" && state != "conflict" {
		return CandidateSummary{}, errs.New(errs.Conflict, "candidate_not_open", "候选已经完成其他决定")
	}
	// Replica cleanup is a prerequisite for the terminal rejected state. The
	// decided_by marker claims the open row before Release so a concurrent
	// decision cannot discard a Replica it no longer owns.
	rejectClaim := ""
	if replicaID != "" {
		if m.replica == nil {
			return CandidateSummary{}, errs.New(errs.Unavailable, "replica_provider_unavailable", "候选关联 Replica，但 Replica provider 尚未绑定")
		}
		rejectClaim = "rejecting:" + originRef
		if err := m.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
			result, err := tx.ExecContext(ctx, `UPDATE res_candidate SET decided_by=?,version=version+1 WHERE id=? AND workspace=? AND state IN ('submitted','checking','clean','conflict') AND (decided_by IS NULL OR decided_by=? )`, rejectClaim, in.Candidate, workspaceID, rejectClaim)
			if err != nil {
				return err
			}
			if rows, rowsErr := result.RowsAffected(); rowsErr != nil || rows != 1 {
				if rowsErr != nil {
					return rowsErr
				}
				return errs.New(errs.Conflict, "candidate_state_changed", "候选已被其他决定占用")
			}
			return nil
		}); err != nil {
			return CandidateSummary{}, err
		}
	}
	if replicaID != "" {
		if _, releaseErr := m.replica.Release(ctx, replica.ReleaseInput{ReplicaID: replicaID, Owner: originRef, Disposition: "discard"}); releaseErr != nil {
			_ = m.clearReplicaRejectClaim(ctx, in.Candidate, workspaceID, rejectClaim)
			return CandidateSummary{}, errs.Wrap(releaseErr, errs.Unavailable, "replica_release_failed", "Replica 释放失败，候选保持可重试状态")
		}
		if err := m.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
			result, err := tx.ExecContext(ctx, `UPDATE res_replica SET candidate_ref=NULL,version=version+1 WHERE id=? AND owner=? AND state='released' AND (candidate_ref=? OR candidate_ref IS NULL OR candidate_ref='')`, replicaID, originRef, in.Candidate)
			if err != nil {
				return err
			}
			if rows, rowsErr := result.RowsAffected(); rowsErr != nil || rows != 1 {
				if rowsErr != nil {
					return rowsErr
				}
				return errs.New(errs.Conflict, "replica_candidate_binding_changed", "Replica 候选引用已被其他操作修改")
			}
			return nil
		}); err != nil {
			_ = m.clearReplicaRejectClaim(ctx, in.Candidate, workspaceID, rejectClaim)
			return CandidateSummary{}, errs.Wrap(err, errs.Unavailable, "replica_release_failed", "无法清理 Replica 候选引用，候选保持可重试状态")
		}
	}
	now := time.Now().UTC().UnixMilli()
	if err := m.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var version int64
		if err := tx.QueryRowContext(ctx, `SELECT version FROM res_candidate WHERE id=? AND workspace=?`, in.Candidate, workspaceID).Scan(&version); err != nil {
			return err
		}
		claimPredicate := ` AND state IN ('submitted','checking','clean','conflict')`
		claimArgs := []any{in.Note, now, in.Candidate, workspaceID}
		if rejectClaim != "" {
			claimPredicate = ` AND state IN ('submitted','checking','clean','conflict') AND decided_by=?`
			claimArgs = append(claimArgs, rejectClaim)
		}
		query := `UPDATE res_candidate SET state='rejected',reject_note=?,decided_at=?,version=version+1 WHERE id=? AND workspace=?` + claimPredicate
		result, err := tx.ExecContext(ctx, query, claimArgs...)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return errs.New(errs.Conflict, "candidate_state_changed", "候选状态已被其他操作修改")
		}
		return m.emitVersion(ctx, event.CandidateStateChanged, in.Candidate, strconv.FormatInt(version+1, 10), map[string]any{"workspace": workspaceID, "state": "rejected"})
	}); err != nil {
		if failure := errs.Normalize(err); failure != nil && (failure.Code == errs.Conflict || failure.Code == errs.Precondition || failure.Code == errs.NotFound || failure.Code == errs.InvalidInput || failure.Code == errs.PermissionDenied) {
			return CandidateSummary{}, failure
		}
		return CandidateSummary{}, errs.Wrap(err, errs.Unavailable, "candidate_reject_failed", "无法持久化候选拒绝")
	}
	if err := m.cleanupReplica(ctx, replicaID, originRef); err != nil {
		return CandidateSummary{}, errs.Wrap(err, errs.UnknownOutcome, "replica_cleanup_pending", "候选已拒绝，但 Replica 目录尚待清理")
	}
	return m.candidateSummary(ctx, workspaceID, in.Candidate)
}

func (m *Manager) cleanupReplica(ctx context.Context, replicaID, owner string) error {
	if replicaID == "" || m.replicaCleaner == nil {
		return nil
	}
	return m.replicaCleaner.Cleanup(ctx, replica.CleanupInput{ReplicaID: replicaID, Owner: owner})
}

type candidateSubmitPlan struct {
	Candidate    string `json:"candidate"`
	Workspace    string `json:"workspace"`
	BaseSnapshot string `json:"base_snapshot"`
	CheckoutID   string `json:"checkout_id"`
	ReplicaID    string `json:"replica_id,omitempty"`
	Artifact     string `json:"-"`
}

type replicaCheckoutBinding struct {
	workspace          string
	snapshot           string
	requester          string
	method             string
	path               string
	baseVersion        sql.NullInt64
	baseSourceRevision sql.NullString
	replicaID          sql.NullString
	released           sql.NullInt64
}

// submitReplica consumes a provider ChangeSet through Core. The provider is
// never allowed to decide workspace ownership or candidate state; Core checks
// the authoritative baseline and lease first, then records only opaque refs.
func (m *Manager) submitReplica(ctx context.Context, in SubmitInput, originKind, originRef string, workspace Workspace, checkout *replicaCheckoutBinding, w base.WorkHandle) (CandidateSummary, error) {
	if m.replica == nil {
		return CandidateSummary{}, errs.New(errs.Unavailable, "replica_provider_unavailable", "候选提交需要已绑定的 Replica provider")
	}
	if checkout != nil {
		if checkout.method != "restic_restore" || checkout.released.Valid {
			return CandidateSummary{}, errs.New(errs.Precondition, "checkout_not_submitable", "只有未释放且已确认恢复的 Replica 取件副本可以提交")
		}
		if checkout.requester == "" {
			return CandidateSummary{}, errs.New(errs.Precondition, "checkout_requester_missing", "取件登记缺少请求者")
		}
		if originRef != checkout.requester {
			return CandidateSummary{}, errs.New(errs.PermissionDenied, "checkout_owner_required", "只能提交当前已认证主体建立的取件副本")
		}
		if in.ReplicaID == "" {
			in.ReplicaID = checkout.replicaID.String
		}
	}
	if err := validateOriginRef(originKind, originRef); err != nil {
		return CandidateSummary{}, err
	}
	if err := validateReplicaID(in.ReplicaID); err != nil {
		return CandidateSummary{}, err
	}
	lockValue, _ := m.replicaSubmitLocks.LoadOrStore(in.ReplicaID, &sync.Mutex{})
	lock := lockValue.(*sync.Mutex)
	lock.Lock()
	defer lock.Unlock()
	if err := m.validateReplicaCoreSchema(ctx); err != nil {
		return CandidateSummary{}, err
	}
	var row struct {
		workspace, owner, baselineID, state, deltaRef string
	}
	err := m.state.DB().QueryRowContext(ctx, `SELECT workspace,owner,baseline_id,state,coalesce(delta_ref,'') FROM res_replica WHERE id=?`, in.ReplicaID).Scan(&row.workspace, &row.owner, &row.baselineID, &row.state, &row.deltaRef)
	if errors.Is(err, sql.ErrNoRows) {
		return CandidateSummary{}, errs.New(errs.NotFound, "replica_not_found", "指定 Replica 不存在")
	}
	if err != nil {
		return CandidateSummary{}, errs.Wrap(err, errs.Unavailable, "replica_unavailable", "无法读取 Core Replica 登记")
	}
	if row.workspace != in.Workspace || row.workspace != workspace.ID {
		return CandidateSummary{}, errs.New(errs.Conflict, "replica_workspace_mismatch", "Replica 属于另一个工作区")
	}
	if row.owner != originRef {
		return CandidateSummary{}, errs.New(errs.PermissionDenied, "replica_owner_required", "只能提交当前 Replica owner 的改动")
	}
	var baseline struct {
		workspace, source, revision, owner string
		resourceVersion                    int64
	}
	err = m.state.DB().QueryRowContext(ctx, `SELECT workspace,source_ref,revision,owner,resource_version FROM res_replica_baseline WHERE id=?`, row.baselineID).Scan(&baseline.workspace, &baseline.source, &baseline.revision, &baseline.owner, &baseline.resourceVersion)
	if errors.Is(err, sql.ErrNoRows) {
		return CandidateSummary{}, errs.New(errs.NotFound, "replica_baseline_not_found", "Replica 基线不存在")
	}
	if err != nil {
		return CandidateSummary{}, errs.Wrap(err, errs.Unavailable, "replica_baseline_unavailable", "无法读取 Replica 基线")
	}
	if baseline.workspace != in.Workspace {
		return CandidateSummary{}, errs.New(errs.Conflict, "replica_baseline_workspace_mismatch", "Replica 基线属于另一个工作区")
	}
	if checkout != nil && checkout.snapshot != baseline.source {
		return CandidateSummary{}, replicaReconcileError("取件基线与 Replica 基线不一致，请重新对账", map[string]any{"replica_id": in.ReplicaID, "checkout_snapshot": checkout.snapshot, "baseline_source": baseline.source})
	}
	// Checkout metadata is part of the immutable Replica binding. Validate it
	// before the idempotent candidate lookup so a retry cannot reuse a
	// candidate through a stale or cross-baseline checkout record. The live
	// Workspace version is checked only for a first submission below.
	if checkout != nil {
		if !checkout.baseSourceRevision.Valid || checkout.baseSourceRevision.String == "" {
			return CandidateSummary{}, replicaReconcileError("取件记录缺少源版本基线，请重新对账", map[string]any{"replica_id": in.ReplicaID})
		}
		if checkout.baseSourceRevision.String != baseline.revision {
			return CandidateSummary{}, replicaReconcileError("取件记录的源版本与 Replica 基线不一致，请重新对账", map[string]any{"replica_id": in.ReplicaID, "checkout_revision": checkout.baseSourceRevision.String, "baseline_revision": baseline.revision})
		}
		if !checkout.baseVersion.Valid {
			return CandidateSummary{}, replicaReconcileError("取件记录缺少 Workspace 资源版本基线，请重新对账", map[string]any{"replica_id": in.ReplicaID})
		}
		if baseline.resourceVersion == 0 || checkout.baseVersion.Int64 != baseline.resourceVersion {
			return CandidateSummary{}, replicaReconcileError("Workspace 资源版本与 Replica 取件基线不一致，请先对账", map[string]any{"replica_id": in.ReplicaID, "checkout_resource_version": checkout.baseVersion.Int64, "baseline_resource_version": baseline.resourceVersion})
		}
	}
	if err := m.validateBaseSnapshot(ctx, in.Workspace, baseline.source); err != nil {
		return CandidateSummary{}, err
	}
	// Once the immutable owner/workspace/baseline binding is verified, an
	// already recorded candidate is safe to resume even if the live Workspace
	// has advanced since the response was lost. Mutable current-version checks
	// belong only to a first capture.
	if existing, found, err := m.replicaCandidate(ctx, in.Workspace, in.ReplicaID, originRef); err != nil {
		return CandidateSummary{}, err
	} else if found {
		if existing.State != "rejected" && existing.State != "merged" && existing.State != "superseded" {
			if err := m.resumeReplicaCandidate(ctx, in.ReplicaID, originRef, row.baselineID, existing.ID); err != nil {
				return CandidateSummary{}, err
			}
		}
		return existing, nil
	}
	if workspace.LatestSnapshot != nil && *workspace.LatestSnapshot != baseline.source {
		return CandidateSummary{}, replicaReconcileError("Workspace 最新快照与 Replica 基线不一致，请先对账", map[string]any{"replica_id": in.ReplicaID, "baseline_source": baseline.source, "current_snapshot": *workspace.LatestSnapshot})
	}
	if workspace.LatestSnapshot == nil {
		return CandidateSummary{}, replicaReconcileError("Workspace 缺少当前最新快照，请先对账", map[string]any{"replica_id": in.ReplicaID, "baseline_source": baseline.source})
	}
	if baseline.resourceVersion == 0 {
		return CandidateSummary{}, replicaReconcileError("Replica 基线缺少 Workspace 资源版本，请先重新物化", map[string]any{"replica_id": in.ReplicaID})
	}
	if baseline.resourceVersion != workspace.Version {
		return CandidateSummary{}, replicaReconcileError("Workspace 资源版本与 Replica 基线不一致，请先对账", map[string]any{"replica_id": in.ReplicaID, "baseline_resource_version": baseline.resourceVersion, "current_resource_version": workspace.Version})
	}
	currentRevision, err := m.SourceRevision(ctx, in.Workspace)
	if err != nil {
		return CandidateSummary{}, err
	}
	if baseline.revision == "" || currentRevision == "" || baseline.revision != currentRevision {
		return CandidateSummary{}, replicaReconcileError("Workspace 源版本已变化，Replica 改动需要先对账", map[string]any{"replica_id": in.ReplicaID, "baseline_revision": baseline.revision, "current_revision": currentRevision})
	}
	if checkout != nil {
		if checkout.baseVersion.Int64 != workspace.Version {
			return CandidateSummary{}, replicaReconcileError("Workspace 资源版本与 Replica 取件基线不一致，请先对账", map[string]any{"replica_id": in.ReplicaID, "checkout_resource_version": checkout.baseVersion.Int64, "current_resource_version": workspace.Version})
		}
	}
	if row.state != "materialized" {
		return CandidateSummary{}, errs.New(errs.Precondition, "replica_not_submitable", "只有已物化且仍可写的 Replica 可以提交")
	}
	nowMillis := time.Now().UTC().UnixMilli()
	var leaseID string
	var leaseExpiry int64
	if err := m.state.DB().QueryRowContext(ctx, `SELECT id,expires_at FROM res_replica_lease WHERE replica=? AND owner=? AND released_at IS NULL ORDER BY expires_at DESC LIMIT 1`, in.ReplicaID, originRef).Scan(&leaseID, &leaseExpiry); errors.Is(err, sql.ErrNoRows) {
		return CandidateSummary{}, replicaReconcileError("Replica lease 已失效，请先重新对账", map[string]any{"replica_id": in.ReplicaID})
	} else if err != nil {
		return CandidateSummary{}, errs.Wrap(err, errs.Unavailable, "replica_lease_unavailable", "无法读取 Core Replica lease")
	}
	if leaseID == "" || leaseExpiry <= nowMillis {
		return CandidateSummary{}, replicaReconcileError("Replica lease 已失效，请先重新对账", map[string]any{"replica_id": in.ReplicaID})
	}
	var activeLease int
	if err := m.state.DB().QueryRowContext(ctx, `SELECT count(*) FROM res_replica_lease WHERE id=? AND replica=? AND owner=? AND released_at IS NULL AND expires_at>?`, leaseID, in.ReplicaID, originRef, nowMillis).Scan(&activeLease); err != nil {
		return CandidateSummary{}, errs.Wrap(err, errs.Unavailable, "replica_lease_unavailable", "无法核对 Core Replica lease")
	}
	if activeLease != 1 {
		return CandidateSummary{}, replicaReconcileError("Replica lease 已失效或归属已变化，请先对账", map[string]any{"replica_id": in.ReplicaID})
	}
	plan := candidateSubmitPlan{Candidate: string(ids.NewCandidate()), Workspace: in.Workspace, BaseSnapshot: baseline.source, ReplicaID: in.ReplicaID}
	var attempt base.AttemptID
	if w != nil {
		attempt, err = w.Intent("candidate.submit", plan)
		if err != nil {
			return CandidateSummary{}, err
		}
	}
	workFailure := func(failure error) error {
		if w == nil {
			return failure
		}
		if outcomeErr := w.Outcome(attempt, nil, failure); outcomeErr != nil {
			return errs.Wrap(outcomeErr, errs.UnknownOutcome, "candidate_outcome_unconfirmed", "Replica 候选失败结果无法确认")
		}
		return failure
	}
	delta, captureErr := m.replica.CaptureDelta(ctx, replica.CaptureDeltaInput{ReplicaID: in.ReplicaID, BaselineID: row.baselineID, Owner: originRef})
	if captureErr != nil {
		failure := errs.Normalize(captureErr)
		if failure != nil && (failure.Reason == "replica_source_changed" || failure.Reason == "replica_lease_lost" || failure.Reason == "replica_baseline_changed" || failure.Reason == "replica_state_changed") {
			captureErr = replicaReconcileError("Replica 捕获时版本或租约已变化，请先对账", map[string]any{"replica_id": in.ReplicaID, "baseline_id": row.baselineID})
		}
		if w != nil {
			if outcomeErr := w.Outcome(attempt, nil, captureErr); outcomeErr != nil {
				return CandidateSummary{}, errs.Wrap(outcomeErr, errs.UnknownOutcome, "candidate_outcome_unconfirmed", "Replica 改动捕获结果无法确认")
			}
		}
		return CandidateSummary{}, captureErr
	}
	if currentRevision, err = m.SourceRevision(ctx, in.Workspace); err != nil {
		return CandidateSummary{}, workFailure(err)
	} else if currentRevision != baseline.revision {
		failure := replicaReconcileError("Workspace 源版本在捕获后发生变化，请先对账", map[string]any{"replica_id": in.ReplicaID, "baseline_revision": baseline.revision, "current_revision": currentRevision})
		return CandidateSummary{}, workFailure(failure)
	}
	if delta.ReplicaID != in.ReplicaID || delta.BaselineID != row.baselineID {
		failure := errs.New(errs.Conflict, "replica_change_set_invalid", "provider 返回的 ChangeSet 身份与 Core Replica 不一致")
		return CandidateSummary{}, workFailure(failure)
	}
	if delta.ArtifactRef != nil {
		if delta.ArtifactRef.Kind != "change_set" || !validOpaqueArtifactRef(delta.ArtifactRef.Ref) {
			failure := errs.New(errs.Conflict, "replica_change_set_invalid", "provider 返回的 ChangeSet 引用类型或格式无效")
			return CandidateSummary{}, workFailure(failure)
		}
	}
	postWorkspace, workspaceErr := m.localPlainWorkspace(ctx, in.Workspace)
	if workspaceErr != nil {
		return CandidateSummary{}, workFailure(workspaceErr)
	}
	if postWorkspace.LatestSnapshot == nil || *postWorkspace.LatestSnapshot != baseline.source || postWorkspace.Version != baseline.resourceVersion {
		failure := replicaReconcileError("Workspace 快照或资源版本在捕获后发生变化，请先对账", map[string]any{"replica_id": in.ReplicaID, "baseline_snapshot": baseline.source, "current_snapshot": nullableWorkspaceSnapshot(postWorkspace.LatestSnapshot), "baseline_resource_version": baseline.resourceVersion, "current_resource_version": postWorkspace.Version})
		return CandidateSummary{}, workFailure(failure)
	}
	workspace = postWorkspace
	if delta.ArtifactRef != nil && delta.ArtifactRef.Ref != "" {
		row.deltaRef = delta.ArtifactRef.Ref
	}
	if row.deltaRef == "" {
		return CandidateSummary{}, workFailure(errs.New(errs.Precondition, "replica_change_set_missing", "Replica 没有可提交的 ChangeSet 引用"))
	}
	if err := m.validateReplicaDeltaArtifact(ctx, in.ReplicaID, row.deltaRef); err != nil {
		return CandidateSummary{}, workFailure(err)
	}

	now := time.Now().UTC().UnixMilli()
	provenance, _ := json.Marshal(map[string]any{"replica_id": in.ReplicaID, "baseline_id": row.baselineID, "source_revision": baseline.revision, "delta_ref": row.deltaRef, "origin_kind": originKind, "origin_ref": originRef, "authority_node": m.node, "submitted_at": now})
	createdOp := string(obs.Context(ctx).Op)
	state := "clean"
	var peerCandidate string
	peerErr := m.state.DB().QueryRowContext(ctx, `SELECT id FROM res_candidate WHERE workspace=? AND base_snapshot=? AND state IN ('submitted','checking','clean','conflict') ORDER BY created_at,id LIMIT 1`, in.Workspace, baseline.source).Scan(&peerCandidate)
	hasPeer := peerErr == nil
	if peerErr != nil && !errors.Is(peerErr, sql.ErrNoRows) {
		return CandidateSummary{}, workFailure(errs.Wrap(peerErr, errs.Unavailable, "candidate_lookup_failed", "无法检查工作区已有候选"))
	}
	var conflictJSON []byte
	if hasPeer {
		state = "conflict"
		conflictJSON, _ = json.Marshal(map[string]any{"base": map[string]any{"snapshot": baseline.source, "source_revision": baseline.revision, "resource_version": baseline.resourceVersion}, "candidate": map[string]any{"replica_id": in.ReplicaID, "delta_ref": row.deltaRef}, "current": map[string]any{"source_revision": currentRevision, "resource_version": workspace.Version, "candidate": peerCandidate}})
	}
	var checkoutID any
	var baseVersion any
	if checkout != nil {
		checkoutID = in.CheckoutID
		baseVersion = checkout.baseVersion.Int64
	} else {
		baseVersion = baseline.resourceVersion
	}
	if err := m.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO res_candidate(id,workspace,base_snapshot,origin_kind,origin_ref,payload_kind,payload_ref,summary,state,conflict,result_snapshot,created_op,created_at,checkout_id,base_resource_version,provenance,payload_artifact,replica_id) VALUES(?,?,?,?,?,'patch',?,?,?, ?,NULL,?,?,?, ?,?,?,?)`, plan.Candidate, in.Workspace, baseline.source, originKind, originRef, row.deltaRef, nullIfEmpty(in.Summary), state, nullIfEmptyBytes(conflictJSON), createdOp, now, checkoutID, baseVersion, string(provenance), row.deltaRef, in.ReplicaID)
		if err != nil {
			return err
		}
		if err := m.emitVersion(ctx, event.CandidateStateChanged, plan.Candidate, "1", map[string]any{"workspace": in.Workspace, "state": state, "base_snapshot": baseline.source, "replica_id": in.ReplicaID}); err != nil {
			return err
		}
		return nil
	}); err != nil {
		if existing, found, lookupErr := m.replicaCandidate(ctx, in.Workspace, in.ReplicaID, originRef); lookupErr == nil && found {
			if w != nil {
				if outcomeErr := w.Outcome(attempt, existing, nil); outcomeErr != nil {
					return CandidateSummary{}, errs.Wrap(outcomeErr, errs.UnknownOutcome, "candidate_outcome_unconfirmed", "候选已可能写入，但无法确认 Work 结果")
				}
			}
			return existing, nil
		}
		if w != nil {
			if outcomeErr := w.Outcome(attempt, nil, err); outcomeErr != nil {
				return CandidateSummary{}, errs.Wrap(outcomeErr, errs.UnknownOutcome, "candidate_outcome_unconfirmed", "Replica 候选持久化结果无法确认")
			}
		}
		return CandidateSummary{}, errs.Wrap(err, errs.Unavailable, "candidate_persist_failed", "无法持久化 Replica 候选")
	}
	if _, err := m.replica.Release(ctx, replica.ReleaseInput{ReplicaID: in.ReplicaID, Owner: originRef, Disposition: "retain", ExpectedBaseline: row.baselineID}); err != nil {
		unknown := errs.Wrap(err, errs.UnknownOutcome, "replica_candidate_release_unknown", "候选已登记，但 Replica 保留结果无法确认")
		unknown.SideEffect = errs.SideEffectPossible
		if w != nil {
			if outcomeErr := w.Outcome(attempt, nil, unknown); outcomeErr != nil {
				return CandidateSummary{}, errs.Wrap(outcomeErr, errs.UnknownOutcome, "candidate_outcome_unconfirmed", "候选保留结果无法确认")
			}
		}
		return CandidateSummary{}, unknown
	}
	if err := m.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE res_replica SET candidate_ref=?,version=version+1 WHERE id=? AND owner=? AND state='retained' AND released_at IS NOT NULL`, plan.Candidate, in.ReplicaID, originRef)
		if err != nil {
			return err
		}
		if rows, rowsErr := result.RowsAffected(); rowsErr != nil || rows != 1 {
			if rowsErr != nil {
				return rowsErr
			}
			return errs.New(errs.Conflict, "replica_candidate_binding_changed", "Replica 保留状态已改变")
		}
		return nil
	}); err != nil {
		unknown := errs.Wrap(err, errs.UnknownOutcome, "replica_candidate_binding_unknown", "候选已登记，但 Replica 引用绑定结果无法确认")
		unknown.SideEffect = errs.SideEffectPossible
		if w != nil {
			if outcomeErr := w.Outcome(attempt, nil, unknown); outcomeErr != nil {
				return CandidateSummary{}, errs.Wrap(outcomeErr, errs.UnknownOutcome, "candidate_outcome_unconfirmed", "候选引用绑定结果无法确认")
			}
		}
		return CandidateSummary{}, unknown
	}
	receipt := CandidateSummary{ID: plan.Candidate, BaseSnapshot: baseline.source, OriginKind: originKind, PayloadKind: "patch", State: state, CreatedAt: now}
	if w != nil {
		if outcomeErr := w.Outcome(attempt, receipt, nil); outcomeErr != nil {
			return CandidateSummary{}, errs.Wrap(outcomeErr, errs.UnknownOutcome, "candidate_outcome_unconfirmed", "Replica 候选已可能写入，但无法确认 Work 结果")
		}
	}
	return receipt, nil
}

func (m *Manager) validateReplicaCoreSchema(ctx context.Context) error {
	for _, table := range []string{"res_replica_baseline", "res_replica", "res_replica_lease", "res_replica_artifact"} {
		var exists int
		if err := m.state.DB().QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&exists); err != nil {
			return errs.Wrap(err, errs.Unavailable, "replica_core_schema_unavailable", "无法检查 Core Replica 登记表")
		}
		if exists != 1 {
			return errs.New(errs.Unavailable, "replica_core_schema_incomplete", "Core Replica 登记表迁移不完整")
		}
	}
	return nil
}

func (m *Manager) replicaCandidate(ctx context.Context, workspace, replicaID, owner string) (CandidateSummary, bool, error) {
	var id, candidateWorkspace, candidateOwner string
	err := m.state.DB().QueryRowContext(ctx, `SELECT id,workspace,coalesce(origin_ref,'') FROM res_candidate WHERE replica_id=? ORDER BY created_at,id LIMIT 1`, replicaID).Scan(&id, &candidateWorkspace, &candidateOwner)
	if errors.Is(err, sql.ErrNoRows) {
		return CandidateSummary{}, false, nil
	}
	if err != nil {
		return CandidateSummary{}, false, errs.Wrap(err, errs.Unavailable, "candidate_lookup_failed", "无法检查已有 Replica 候选")
	}
	if candidateWorkspace != workspace {
		return CandidateSummary{}, false, errs.New(errs.Conflict, "replica_candidate_workspace_mismatch", "Replica 候选属于另一个工作区")
	}
	if candidateOwner != "" && candidateOwner != owner {
		return CandidateSummary{}, false, errs.New(errs.PermissionDenied, "replica_candidate_owner_required", "只能读取当前 Replica owner 的候选")
	}
	result, err := m.candidateSummary(ctx, workspace, id)
	return result, err == nil, err
}

func (m *Manager) clearReplicaRejectClaim(ctx context.Context, candidate, workspace, claim string) error {
	return m.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE res_candidate SET decided_by=NULL,version=version+1 WHERE id=? AND workspace=? AND state IN ('submitted','checking','clean','conflict') AND decided_by=?`, candidate, workspace, claim)
		return err
	})
}

func (m *Manager) resumeReplicaCandidate(ctx context.Context, replicaID, owner, baselineID, candidateID string) error {
	var state, candidateRef, replicaOwner string
	err := m.state.DB().QueryRowContext(ctx, `SELECT state,coalesce(candidate_ref,''),owner FROM res_replica WHERE id=?`, replicaID).Scan(&state, &candidateRef, &replicaOwner)
	if errors.Is(err, sql.ErrNoRows) {
		return errs.New(errs.NotFound, "replica_not_found", "候选绑定的 Replica 不存在")
	}
	if err != nil {
		return errs.Wrap(err, errs.Unavailable, "replica_unavailable", "无法读取候选绑定的 Replica")
	}
	if replicaOwner != owner {
		return errs.New(errs.PermissionDenied, "replica_owner_required", "只能恢复当前 Replica owner 的候选")
	}
	if candidateRef != "" && candidateRef != candidateID {
		return errs.New(errs.Conflict, "replica_candidate_binding_changed", "Replica 已绑定另一个候选")
	}
	if state == "materialized" {
		if _, err := m.replica.Release(ctx, replica.ReleaseInput{ReplicaID: replicaID, Owner: owner, Disposition: "retain", ExpectedBaseline: baselineID}); err != nil {
			unknown := errs.Wrap(err, errs.UnknownOutcome, "replica_candidate_release_unknown", "已有候选，但 Replica 保留结果无法确认")
			unknown.SideEffect = errs.SideEffectPossible
			return unknown
		}
		state = "retained"
	}
	if state != "retained" {
		return errs.New(errs.UnknownOutcome, "replica_candidate_state_unknown", "已有候选，但 Replica 未处于可保留状态")
	}
	if inspector, ok := m.replica.(replica.Inspector); ok {
		observed, inspectErr := inspector.Inspect(ctx, replica.InspectInput{ReplicaID: replicaID, Owner: owner})
		if inspectErr != nil {
			return errs.Wrap(inspectErr, errs.UnknownOutcome, "replica_candidate_state_unknown", "已有候选，但 provider Replica 状态无法确认")
		}
		if observed.State != "retained" || observed.BaselineID != baselineID {
			return errs.New(errs.UnknownOutcome, "replica_candidate_state_unknown", "已有候选，但 provider Replica 与 Core 保留状态不一致")
		}
	}
	if candidateRef == candidateID {
		return nil
	}
	return m.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE res_replica SET candidate_ref=?,version=version+1 WHERE id=? AND owner=? AND state='retained' AND released_at IS NOT NULL AND (candidate_ref IS NULL OR candidate_ref='')`, candidateID, replicaID, owner)
		if err != nil {
			return err
		}
		if rows, rowsErr := result.RowsAffected(); rowsErr != nil || rows != 1 {
			if rowsErr != nil {
				return rowsErr
			}
			return errs.New(errs.Conflict, "replica_candidate_binding_changed", "Replica 候选引用绑定已改变")
		}
		return nil
	})
}

func (m *Manager) validateReplicaDeltaArtifact(ctx context.Context, replicaID, ref string) error {
	if !validOpaqueArtifactRef(ref) {
		return errs.New(errs.InvalidInput, "replica_change_set_invalid", "Replica ChangeSet 引用格式无效")
	}
	var artifactReplica, kind string
	var released sql.NullInt64
	err := m.state.DB().QueryRowContext(ctx, `SELECT replica,kind,released_at FROM res_replica_artifact WHERE ref=?`, ref).Scan(&artifactReplica, &kind, &released)
	if errors.Is(err, sql.ErrNoRows) {
		return errs.New(errs.Precondition, "replica_change_set_invalid", "Replica ChangeSet 引用未登记在 Core")
	}
	if err != nil {
		return errs.Wrap(err, errs.Unavailable, "replica_change_set_unavailable", "无法核对 Replica ChangeSet 引用")
	}
	if artifactReplica != replicaID || kind != "change_set" || released.Valid {
		return errs.New(errs.Conflict, "replica_change_set_invalid", "Replica ChangeSet 引用归属、类型或生命周期无效")
	}
	return nil
}

func replicaReconcileError(message string, details map[string]any) *errs.Error {
	err := errs.New(errs.Conflict, "replica_reconcile_required", message)
	for key, value := range details {
		err.With(key, value)
	}
	err.NextActions = []base.Suggestion{{Op: "replica.reconcile", Why: "重新核对 Replica 基线、源版本和租约"}}
	return err
}

func tableColumnAvailable(ctx context.Context, db *sql.DB, table, column string) (bool, error) {
	rows, err := db.QueryContext(ctx, `PRAGMA table_info(`+table+`)`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var cid, notNull, pk int
		var name, declared string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &declared, &notNull, &defaultValue, &pk); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	return false, nil
}

func (m *Manager) localPlainWorkspace(ctx context.Context, id string) (Workspace, error) {
	w, err := m.Workspace(ctx, id)
	if err != nil {
		return Workspace{}, err
	}
	if w.AuthorityNode != m.node || w.AuthorityState != "online" {
		return Workspace{}, errs.New(errs.Precondition, "not_authority", "只有在线的本机权威节点能处理候选")
	}
	if w.Kind != "plain" || w.SourceKind != "local" {
		return Workspace{}, errs.New(errs.Precondition, "candidate_workspace_kind_unsupported", "当前候选只支持本机 plain 工作区")
	}
	if w.State != "active" {
		return Workspace{}, errs.New(errs.Precondition, "workspace_inactive", "工作区未处于活动状态")
	}
	var localDirs string
	if err := m.state.DB().QueryRowContext(ctx, `SELECT local_dirs FROM res_workspace WHERE id=?`, id).Scan(&localDirs); err != nil {
		return Workspace{}, errs.Wrap(err, errs.Unavailable, "workspace_local_dirs_unavailable", "无法读取工作区派生目录配置")
	}
	var excluded []string
	if err := json.Unmarshal([]byte(localDirs), &excluded); err != nil {
		return Workspace{}, errs.Wrap(err, errs.Unavailable, "workspace_local_dirs_invalid", "工作区派生目录登记不可解析")
	}
	if len(excluded) != 0 {
		return Workspace{}, errs.New(errs.Precondition, "candidate_local_dirs_unsupported", "当前角色只支持 local_dirs 为空的工作区")
	}
	return w, nil
}

func (m *Manager) validateBaseSnapshot(ctx context.Context, workspace, snapshot string) error {
	kind, _, err := ids.Parse(snapshot)
	if err != nil || kind != ids.KindSnapshot {
		return errs.New(errs.InvalidInput, "invalid_snapshot_id", "候选基线需要完整快照编号")
	}
	var abandoned int
	if err := m.state.DB().QueryRowContext(ctx, `SELECT abandoned FROM res_snapshot WHERE workspace=? AND id=?`, workspace, snapshot).Scan(&abandoned); errors.Is(err, sql.ErrNoRows) {
		return errs.New(errs.NotFound, "base_snapshot_not_found", "候选基线快照尚未登记")
	} else if err != nil {
		return errs.Wrap(err, errs.Unavailable, "base_snapshot_unavailable", "无法读取候选基线快照")
	} else if abandoned != 0 {
		return errs.New(errs.Precondition, "base_snapshot_abandoned", "候选不能基于已放弃快照")
	}
	return nil
}

func (m *Manager) candidateSummary(ctx context.Context, workspace, id string) (CandidateSummary, error) {
	var result CandidateSummary
	err := m.state.DB().QueryRowContext(ctx, `SELECT id,base_snapshot,origin_kind,payload_kind,state,result_snapshot,created_at FROM res_candidate WHERE id=? AND workspace=?`, id, workspace).Scan(&result.ID, &result.BaseSnapshot, &result.OriginKind, &result.PayloadKind, &result.State, &result.ResultSnapshot, &result.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return CandidateSummary{}, errs.New(errs.NotFound, "candidate_not_found", "候选尚未登记")
	}
	if err != nil {
		return CandidateSummary{}, errs.Wrap(err, errs.Unavailable, "candidate_read_failed", "无法读取候选")
	}
	return result, nil
}

func validateWorkspaceID(id string) error {
	kind, _, err := ids.Parse(id)
	if err != nil || kind != ids.KindWorkspace {
		return errs.New(errs.InvalidInput, "invalid_workspace_id", "需要完整工作区编号")
	}
	return nil
}

func validateCandidateID(id string) error {
	kind, _, err := ids.Parse(id)
	if err != nil || kind != ids.KindCandidate {
		return errs.New(errs.InvalidInput, "invalid_candidate_id", "需要完整候选编号")
	}
	return nil
}

func validateCheckoutID(id string) error {
	if !strings.HasPrefix(id, "co_") {
		return errs.New(errs.InvalidInput, "checkout_id_invalid", "需要完整取件编号")
	}
	if _, err := ulid.ParseStrict(strings.TrimPrefix(id, "co_")); err != nil {
		return errs.Wrap(err, errs.InvalidInput, "checkout_id_invalid", "需要完整取件编号")
	}
	return nil
}

func validateReplicaID(id string) error {
	if !strings.HasPrefix(id, "rep_") {
		return errs.New(errs.InvalidInput, "replica_id_invalid", "需要完整 Replica 编号")
	}
	if _, err := ulid.ParseStrict(strings.TrimPrefix(id, "rep_")); err != nil {
		return errs.Wrap(err, errs.InvalidInput, "replica_id_invalid", "需要完整 Replica 编号")
	}
	return nil
}

func validOpaqueArtifactRef(ref string) bool {
	return strings.HasPrefix(ref, "art_") && func() bool {
		_, err := ulid.ParseStrict(strings.TrimPrefix(ref, "art_"))
		return err == nil
	}()
}

func callerOrigin(ctx context.Context) (string, string, error) {
	p := authz.Identity(ctx)
	if p.ID == "" {
		return "", "", errs.New(errs.PermissionDenied, "principal_required", "候选提交需要已认证主体")
	}
	if p.ViaNode != "" {
		return "", "", errs.New(errs.Precondition, "cross_node_submit_unsupported", "当前不接受跨节点候选提交")
	}
	if p.AgentThread != "" {
		if err := validateOriginRef("agent", p.AgentThread); err != nil {
			return "", "", err
		}
		return "agent", p.AgentThread, nil
	}
	if meta := obs.Context(ctx); meta.Session != "" {
		if err := validateOriginRef("client", meta.Session); err != nil {
			return "", "", err
		}
		return "client", meta.Session, nil
	}
	if err := validateOriginRef("client", p.ID); err != nil {
		return "", "", err
	}
	return "client", p.ID, nil
}

func validateOriginRef(kind, ref string) error {
	if ref == "" {
		return errs.New(errs.InvalidInput, "candidate_origin_ref_required", "候选需要来源引用")
	}
	parsed, _, err := ids.Parse(ref)
	if err != nil {
		return errs.Wrap(err, errs.InvalidInput, "candidate_origin_ref_invalid", "候选来源引用无效")
	}
	switch kind {
	case "agent":
		if parsed != ids.KindThread && parsed != ids.KindAgent {
			return errs.New(errs.InvalidInput, "candidate_origin_ref_invalid", "Agent 候选来源需要线程或身份引用")
		}
	case "client":
		if parsed != ids.KindSession && parsed != ids.KindClient && parsed != ids.KindPrincipal {
			return errs.New(errs.InvalidInput, "candidate_origin_ref_invalid", "客户端候选来源需要会话或客户端引用")
		}
	case "offline", "external":
		if parsed != ids.KindNode && parsed != ids.KindExternal {
			return errs.New(errs.InvalidInput, "candidate_origin_ref_invalid", "离线或外部候选来源需要节点或外部引用")
		}
	case "coordinator":
		if parsed != ids.KindThread && parsed != ids.KindSession {
			return errs.New(errs.InvalidInput, "candidate_origin_ref_invalid", "协调者候选来源需要线程或会话引用")
		}
	}
	return nil
}

func copyCheckoutTree(ctx context.Context, src, dst string) error {
	if err := contextErr(ctx); err != nil {
		return err
	}
	if err := os.Mkdir(dst, 0700); err != nil {
		return err
	}
	realSource, err := filepath.EvalSymlinks(src)
	if err != nil {
		return err
	}
	return filepath.WalkDir(src, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := contextErr(ctx); err != nil {
			return err
		}
		if path == src {
			return nil
		}
		relative, err := filepath.Rel(src, path)
		if err != nil || relative == "." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			return fmt.Errorf("invalid checkout entry path %q", path)
		}
		target := filepath.Join(dst, relative)
		if !strings.HasPrefix(target, filepath.Clean(dst)+string(filepath.Separator)) {
			return fmt.Errorf("checkout entry escapes artifact")
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("checkout contains unsupported symbolic link %q", relative)
		}
		realPath, err := filepath.EvalSymlinks(path)
		if err != nil || !inside(realSource, realPath) {
			return fmt.Errorf("checkout entry escapes source boundary %q", relative)
		}
		if entry.IsDir() {
			return os.Mkdir(target, 0700)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("checkout contains unsupported file %q", relative)
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		openedInfo, err := in.Stat()
		if err != nil || !openedInfo.Mode().IsRegular() {
			_ = in.Close()
			return fmt.Errorf("checkout file changed during copy %q", relative)
		}
		out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm()&0700)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(out, in)
		inputCloseErr := in.Close()
		closeErr := out.Close()
		if inputCloseErr != nil {
			return inputCloseErr
		}
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	})
}

func candidateArtifactError(err error) error {
	if e := errs.Normalize(err); e != nil {
		return e
	}
	return errs.Wrap(err, errs.Unavailable, "candidate_artifact_failed", "无法复制候选载荷")
}

func contextErr(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return errs.Wrap(err, errs.Cancelled, "cancelled", "候选操作已取消")
	}
	return nil
}

func nullableNullString(value sql.NullString) any {
	if !value.Valid {
		return nil
	}
	return value.String
}

func nullableWorkspaceSnapshot(value *string) any {
	if value == nil {
		return nil
	}
	return *value
}

func nullableNullInt64(value sql.NullInt64) any {
	if !value.Valid {
		return nil
	}
	return value.Int64
}

func nullableVersionString(value sql.NullInt64) any {
	if !value.Valid {
		return nil
	}
	return strconv.FormatInt(value.Int64, 10)
}

func nullIfEmpty(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func nullIfEmptyBytes(value []byte) any {
	if len(value) == 0 {
		return nil
	}
	return string(value)
}
