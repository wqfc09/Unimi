package files

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/wqfc09/unimi/core/contract/base"
	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/roles/replica"
)

const (
	materializerProvider = "restic+manifest_copy"
	materializerMode     = "manifest_copy"
	materializerRole     = replica.Role + "@" + replica.Version
	replicaLeaseTTL      = 30 * time.Minute
)

var defaultReplicaExcludes = []string{"node_modules", "build", "dist", "target", "__pycache__", ".venv"}

// Probe reports the currently supported compatibility provider without creating
// a checkout or writing a database row.
func (m *CheckoutManager) Probe(ctx context.Context, in replica.ProbeInput) (replica.ProbeReceipt, error) {
	if err := validateProbeInput(in); err != nil {
		return replica.ProbeReceipt{}, err
	}
	if err := contextError(ctx); err != nil {
		return replica.ProbeReceipt{}, err
	}
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		return replica.ProbeReceipt{Provider: materializerProvider, Mode: materializerMode, Reason: "当前 provider 只在 darwin/linux 提供 no-follow 文件边界"}, nil
	}
	if in.Mode != "" && in.Mode != materializerMode {
		return replica.ProbeReceipt{}, errs.New(errs.Precondition, "replica_mode_unsupported", "当前 provider 只支持 manifest_copy")
	}
	if !replicaRootSecure(m.root) || m.snapshots == nil || m.snapshots.Location() == "" {
		return replica.ProbeReceipt{Provider: materializerProvider, Mode: materializerMode, Reason: "受控 Replica 根或 snapshot provider 不可用"}, nil
	}
	return replica.ProbeReceipt{Provider: materializerProvider, Mode: materializerMode, Ready: true}, nil
}

// Baseline 记录快照声明的固定源版本；各副本使用自己经核验的恢复清单。
func (m *CheckoutManager) Baseline(ctx context.Context, in replica.BaselineInput) (replica.BaselineReceipt, error) {
	if err := validateBaselineInput(in); err != nil {
		return replica.BaselineReceipt{}, err
	}
	if err := contextError(ctx); err != nil {
		return replica.BaselineReceipt{}, err
	}
	resourceVersion, err := m.validateReplicaSource(ctx, in)
	if err != nil {
		return replica.BaselineReceipt{}, err
	}
	excludes := normalizeExcludes(in.Excludes, false)
	var receipt replica.BaselineReceipt
	err = m.store.Tx(ctx, func(tx host.Tx) error {
		var captured int64
		var existingOwner string
		var existingVersion int64
		err := tx.QueryRowContext(ctx, `SELECT id,manifest_ref,owner,resource_version,captured_at FROM p_filesystem_replica_baseline WHERE workspace=? AND source_ref=? AND revision=?`, in.Workspace, in.Source, in.Revision).Scan(&receipt.BaselineID, &receipt.ManifestRef, &existingOwner, &existingVersion, &captured)
		if err == nil {
			receipt.Workspace, receipt.Source, receipt.Revision = in.Workspace, in.Source, in.Revision
			receipt.ResourceVersion = existingVersion
			receipt.CapturedAt = time.UnixMilli(captured).UTC()
			// A Baseline is the immutable source fact shared by all child
			// Replicas derived from the same Workspace revision. Its persisted
			// owner is the creator/lineage marker, not the owner of a child
			// Replica. Reuse that marker when checking the Core mirror so a new
			// child does not appear to mutate the existing baseline.
			coreInput := in
			coreInput.Owner = existingOwner
			return syncCoreBaseline(ctx, tx, coreInput, receipt, excludes)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		now := time.Now().UTC()
		receipt = replica.BaselineReceipt{
			BaselineID:      newOpaqueID("base_"),
			Workspace:       in.Workspace,
			Source:          in.Source,
			Revision:        in.Revision,
			ResourceVersion: resourceVersion,
			ManifestRef:     newOpaqueID("manifest_"),
			CapturedAt:      now,
		}
		manifestJSON, marshalErr := json.Marshal([]replica.ManifestEntry{})
		if marshalErr != nil {
			return marshalErr
		}
		excludesJSON, marshalErr := json.Marshal(excludes)
		if marshalErr != nil {
			return marshalErr
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO p_filesystem_replica_baseline(id,workspace,source_ref,revision,manifest_ref,manifest,excludes,owner,resource_version,captured_at) VALUES(?,?,?,?,?,?,?,?,?,?)`, receipt.BaselineID, in.Workspace, in.Source, in.Revision, receipt.ManifestRef, string(manifestJSON), string(excludesJSON), in.Owner, receipt.ResourceVersion, now.UnixMilli()); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO p_filesystem_replica_manifest(ref,baseline,entries,created_at) VALUES(?,?,?,?)`, receipt.ManifestRef, receipt.BaselineID, string(manifestJSON), now.UnixMilli()); err != nil {
			return err
		}
		return syncCoreBaseline(ctx, tx, in, receipt, excludes)
	})
	if err != nil {
		if failure := errs.Normalize(err); failure != nil && failure.Code == errs.Conflict {
			return replica.BaselineReceipt{}, err
		}
		return replica.BaselineReceipt{}, errs.Wrap(err, errs.Unavailable, "replica_baseline_unavailable", "无法登记 Replica 基线")
	}
	return receipt, nil
}

func (m *CheckoutManager) validateReplicaSource(ctx context.Context, in replica.BaselineInput) (int64, error) {
	if !validSourceRef(in.Source) {
		return 0, errs.New(errs.Precondition, "replica_source_unsupported", "当前 restic materializer 只接受逻辑快照引用")
	}
	workspace, err := m.resources.Get(ctx, host.ResourceRef{Kind: string(ids.KindWorkspace), ID: in.Workspace})
	if err != nil {
		return 0, errs.Wrap(err, errs.Precondition, "replica_workspace_unavailable", "Replica 基线工作区不存在或不可用")
	}
	var workspaceData host.WorkspaceData
	if err := json.Unmarshal(workspace.Data, &workspaceData); err != nil {
		return 0, errs.Wrap(err, errs.Unavailable, "replica_workspace_invalid", "Replica 基线工作区登记不可解析")
	}
	if workspaceData.State != "active" || (workspaceData.AuthorityState != "" && workspaceData.AuthorityState != "online") {
		return 0, errs.New(errs.Precondition, "replica_workspace_not_authority", "Replica 基线需要在线权威工作区")
	}
	return workspace.Version, m.requireSnapshotRevision(ctx, in.Workspace, in.Source, in.Revision)
}

// Materialize wraps the existing restic Restore path. The generated checkout
// directory and lease stay private; callers receive only replica/path refs.
func (m *CheckoutManager) Materialize(ctx context.Context, in replica.MaterializeInput) (receipt replica.ReplicaReceipt, retErr error) {
	if err := validateMaterializeInput(in); err != nil {
		return replica.ReplicaReceipt{}, err
	}
	if err := contextError(ctx); err != nil {
		return replica.ReplicaReceipt{}, err
	}
	var baseline struct {
		workspace, source, revision, manifestRef, owner, excludes string
	}
	err := m.store.DB().QueryRowContext(ctx, `SELECT workspace,source_ref,revision,manifest_ref,owner,excludes FROM p_filesystem_replica_baseline WHERE id=?`, in.BaselineID).Scan(&baseline.workspace, &baseline.source, &baseline.revision, &baseline.manifestRef, &baseline.owner, &baseline.excludes)
	if errors.Is(err, sql.ErrNoRows) {
		return replica.ReplicaReceipt{}, errs.New(errs.NotFound, "replica_baseline_not_found", "Replica 基线不存在")
	}
	if err != nil {
		return replica.ReplicaReceipt{}, errs.Wrap(err, errs.Unavailable, "replica_baseline_unavailable", "无法读取 Replica 基线")
	}
	if err := m.requireSnapshotRevision(ctx, baseline.workspace, baseline.source, baseline.revision); err != nil {
		return replica.ReplicaReceipt{}, err
	}
	// Baselines are immutable source facts and may be shared by multiple
	// child owners. The newly materialized Replica and its lease remain bound
	// to in.Owner below; baseline.owner records only the baseline lineage.
	if in.Mode != "" && in.Mode != materializerMode {
		return replica.ReplicaReceipt{}, errs.New(errs.Precondition, "replica_mode_unsupported", "当前 provider 只支持 manifest_copy")
	}
	workRef := in.WorkRef
	if in.Work != nil {
		derivedWorkRef := string(in.Work.ID())
		if workRef != "" && workRef != derivedWorkRef {
			return replica.ReplicaReceipt{}, errs.New(errs.Conflict, "replica_work_mismatch", "Replica WorkRef 与 Work ID 不一致")
		}
		workRef = derivedWorkRef
	}
	if workRef != "" && !validWorkRef(workRef) {
		return replica.ReplicaReceipt{}, errs.New(errs.InvalidInput, "replica_work_invalid", "Replica WorkRef 无效")
	}
	if in.CheckoutID != "" {
		var checkoutWorkspace, checkoutSnapshot, checkoutRequester, checkoutMethod, checkoutReplica string
		var checkoutResourceVersion sql.NullInt64
		var checkoutSourceRevision sql.NullString
		if err := m.store.DB().QueryRowContext(ctx, `SELECT workspace,snapshot,requester,method,coalesce(replica_id,''),base_resource_version,base_source_revision FROM p_filesystem_checkout WHERE id=? AND released_at IS NULL`, in.CheckoutID).Scan(&checkoutWorkspace, &checkoutSnapshot, &checkoutRequester, &checkoutMethod, &checkoutReplica, &checkoutResourceVersion, &checkoutSourceRevision); errors.Is(err, sql.ErrNoRows) {
			return replica.ReplicaReceipt{}, errs.New(errs.NotFound, "checkout_not_found", "Replica 绑定的取件记录不存在或已释放")
		} else if err != nil {
			return replica.ReplicaReceipt{}, errs.Wrap(err, errs.Unavailable, "checkout_unavailable", "无法读取 Replica 绑定的取件记录")
		}
		if checkoutMethod != "restic_restore" {
			return replica.ReplicaReceipt{}, errs.New(errs.Precondition, "checkout_method_unsupported", "Replica 只能绑定已确认的 restic_restore 取件副本")
		}
		if checkoutWorkspace != baseline.workspace || checkoutSnapshot != baseline.source || checkoutRequester != in.Owner {
			return replica.ReplicaReceipt{}, errs.New(errs.PermissionDenied, "checkout_replica_binding_invalid", "取件工作区、快照或 owner 与 Replica 基线不一致")
		}
		// 元数据版本由各自在登记时记录，源内容的一致性取决于固定快照版本。
		if !checkoutResourceVersion.Valid || !checkoutSourceRevision.Valid || checkoutSourceRevision.String != baseline.revision {
			return replica.ReplicaReceipt{}, errs.New(errs.Conflict, "replica_checkout_baseline_mismatch", "取件登记的基线版本与 Replica 基线不一致，请重新准备取件")
		}
		if checkoutReplica != "" && checkoutReplica != in.ReplicaID {
			return replica.ReplicaReceipt{}, errs.New(errs.Conflict, "checkout_replica_binding_changed", "取件已绑定另一个 Replica")
		}
	}
	// Materialize is naturally idempotent once the same Replica has reached a
	// usable state. A retry after an acknowledged provider write must return the
	// existing receipt instead of trying to recreate its directory or lease. An
	// in-flight/unknown row remains a conflict/unknown outcome so a second Agent
	// can never take over the same Replica by repeating the request.
	var existing struct {
		baselineID, owner, provider, materializer, mode, state, pathRef, path, leaseID, workRef, verifiedRevision string
		leaseExpiry, materializedAt                                                                               int64
	}
	existingErr := m.store.DB().QueryRowContext(ctx, `SELECT baseline_id,owner,provider,materializer,mode,state,path_ref,path,coalesce(lease_id,''),coalesce(lease_expires_at,0),coalesce(materialized_at,0),coalesce(work_ref,''),coalesce(verified_source_revision,'') FROM p_filesystem_replica WHERE id=?`, in.ReplicaID).
		Scan(&existing.baselineID, &existing.owner, &existing.provider, &existing.materializer, &existing.mode, &existing.state, &existing.pathRef, &existing.path, &existing.leaseID, &existing.leaseExpiry, &existing.materializedAt, &existing.workRef, &existing.verifiedRevision)
	if existingErr == nil {
		if existing.owner != in.Owner {
			return replica.ReplicaReceipt{}, errs.New(errs.PermissionDenied, "replica_owner_required", "只有 Replica owner 能重试物化")
		}
		if existing.baselineID != in.BaselineID {
			return replica.ReplicaReceipt{}, errs.New(errs.Conflict, "replica_baseline_changed", "Replica 已绑定另一个不可变基线")
		}
		if existing.provider != materializerProvider || existing.materializer != materializerRole || existing.mode != materializerMode {
			return replica.ReplicaReceipt{}, errs.New(errs.Conflict, "replica_provider_changed", "Replica 已绑定另一个 provider 或物化模式")
		}
		if existing.workRef != workRef {
			return replica.ReplicaReceipt{}, errs.New(errs.Conflict, "replica_work_mismatch", "Replica 已绑定另一个 Work")
		}
		var boundCheckout string
		if err := m.store.DB().QueryRowContext(ctx, `SELECT id FROM p_filesystem_checkout WHERE replica_id=? AND released_at IS NULL ORDER BY id LIMIT 1`, in.ReplicaID).Scan(&boundCheckout); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return replica.ReplicaReceipt{}, errs.Wrap(err, errs.Unavailable, "checkout_unavailable", "无法读取 Replica 取件绑定")
		}
		if boundCheckout != in.CheckoutID {
			return replica.ReplicaReceipt{}, errs.New(errs.Conflict, "checkout_replica_binding_changed", "Replica 已绑定另一个取件记录")
		}
		bound := replica.ReplicaReceipt{ReplicaID: in.ReplicaID, BaselineID: in.BaselineID, Owner: in.Owner, Provider: existing.provider, Materializer: existing.materializer, PathRef: existing.pathRef, Handle: existing.pathRef, State: existing.state, LeaseID: existing.leaseID}
		switch existing.state {
		case "materialized":
			if existing.verifiedRevision != baseline.revision {
				return replica.ReplicaReceipt{}, errs.New(errs.Conflict, "replica_snapshot_unverified", "Replica 缺少固定快照恢复核验，请准备新副本")
			}
			if existing.leaseID == "" || existing.leaseExpiry <= time.Now().UTC().UnixMilli() {
				return replica.ReplicaReceipt{}, errs.New(errs.Conflict, "replica_lease_lost", "Replica lease 已过期，不能通过重试重新占用")
			}
			if existing.pathRef != in.ReplicaID || !checkoutPathSecure(existing.path, m.root, in.ReplicaID) {
				return replica.ReplicaReceipt{}, errs.New(errs.UnknownOutcome, "replica_path_untrusted", "Replica 已登记但受控工作目录无法确认")
			}
			if err := m.verifyCoreMaterialized(ctx, in.ReplicaID, in.Owner, in.BaselineID, existing.leaseID); err != nil {
				return replica.ReplicaReceipt{}, err
			}
			bound.MaterializedAt = time.UnixMilli(existing.materializedAt).UTC()
			return bound, nil
		case "materializing", "capturing":
			if existing.leaseExpiry > time.Now().UTC().UnixMilli() {
				return replica.ReplicaReceipt{}, errs.New(errs.Conflict, "replica_in_progress", "Replica 正在由已有请求处理，不能并发物化")
			}
			bound.State = "unknown"
			if unknownErr := m.markReplicaUnknown(ctx, in.ReplicaID); unknownErr != nil {
				return bound, errs.Wrap(unknownErr, errs.UnknownOutcome, "replica_state_unknown", "过期 Replica 物化状态无法对账")
			}
			return bound, errs.New(errs.UnknownOutcome, "replica_state_unknown", "Replica 物化任务已过期，必须先完成 Core 对账")
		case "unknown":
			return bound, errs.New(errs.UnknownOutcome, "replica_state_unknown", "Replica 物化结果未知，必须先完成对账")
		default:
			return replica.ReplicaReceipt{}, errs.New(errs.Conflict, "replica_state_changed", "Replica 已结束，不能重新物化相同 ID")
		}
	} else if !errors.Is(existingErr, sql.ErrNoRows) {
		return replica.ReplicaReceipt{}, errs.Wrap(existingErr, errs.Unavailable, "replica_unavailable", "无法检查已有 Replica")
	}
	pathRef := in.ReplicaID
	privatePath := filepath.Join(m.root, in.ReplicaID)
	if in.Destination != "" {
		absolute, absErr := filepath.Abs(in.Destination)
		if absErr != nil || filepath.Clean(absolute) != filepath.Clean(privatePath) {
			return replica.ReplicaReceipt{}, errs.New(errs.PermissionDenied, "replica_destination_untrusted", "物化目标必须是 provider 为该 Replica 分配的受控目录")
		}
	}
	if !newReplicaPathSecure(privatePath, m.root, in.ReplicaID) {
		return replica.ReplicaReceipt{}, errs.New(errs.PermissionDenied, "replica_path_invalid", "Replica 路径不在受控根目录内")
	}
	if _, statErr := os.Lstat(privatePath); statErr == nil {
		return replica.ReplicaReceipt{}, errs.New(errs.Conflict, "replica_path_exists", "Replica 路径已有数据且禁止覆盖")
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return replica.ReplicaReceipt{}, errs.Wrap(statErr, errs.Unavailable, "replica_path_unavailable", "无法检查 Replica 路径")
	}
	now := time.Now().UTC()
	leaseID := newOpaqueID("ls_")
	if err := m.store.Tx(ctx, func(tx host.Tx) error {
		if in.CheckoutID != "" {
			// 与副本和租约一次登记，恢复结果未知时仍能从同一取件找到原副本。
			result, err := tx.ExecContext(ctx, `UPDATE p_filesystem_checkout SET replica_id=? WHERE id=? AND workspace=? AND snapshot=? AND requester=? AND method='restic_restore' AND base_source_revision=? AND released_at IS NULL AND (replica_id IS NULL OR replica_id='')`, in.ReplicaID, in.CheckoutID, baseline.workspace, baseline.source, in.Owner, baseline.revision)
			if err != nil {
				return err
			}
			rows, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if rows != 1 {
				return errs.New(errs.Conflict, "checkout_replica_binding_changed", "取件与 Replica 绑定已改变")
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO p_filesystem_replica(id,workspace,owner,provider,materializer,baseline_id,baseline_ref,baseline_manifest_ref,mode,state,path_ref,path,work_ref,lease_id,lease_expires_at,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, in.ReplicaID, baseline.workspace, in.Owner, materializerProvider, materializerRole, in.BaselineID, baseline.manifestRef, nil, materializerMode, "materializing", pathRef, privatePath, nullIfEmpty(workRef), leaseID, now.Add(replicaLeaseTTL).UnixMilli(), now.UnixMilli()); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO p_filesystem_replica_lease(id,replica,owner,expires_at,renewed_at) VALUES(?,?,?,?,?)`, leaseID, in.ReplicaID, in.Owner, now.Add(replicaLeaseTTL).UnixMilli(), now.UnixMilli()); err != nil {
			return err
		}
		return syncCoreMaterializing(ctx, tx, baseline, in, leaseID, now, workRef)
	}); err != nil {
		if failure := errs.Normalize(err); failure != nil && failure.Reason == "checkout_replica_binding_changed" {
			return replica.ReplicaReceipt{}, err
		}
		return replica.ReplicaReceipt{}, errs.Wrap(err, errs.Conflict, "replica_claim_failed", "无法登记 Replica owner 或租约")
	}
	receipt = replica.ReplicaReceipt{ReplicaID: in.ReplicaID, BaselineID: in.BaselineID, Owner: in.Owner, Provider: materializerProvider, Materializer: materializerRole, PathRef: pathRef, Handle: pathRef, State: "materializing", LeaseID: leaseID}
	var attempt host.AttemptID
	if in.Work != nil {
		attempt, err = in.Work.Intent("filesystem.replica.materialize", replica.ReplicaReceipt{ReplicaID: in.ReplicaID, BaselineID: in.BaselineID, Owner: in.Owner, Provider: materializerProvider, Materializer: materializerRole, PathRef: pathRef, Handle: pathRef, State: "materializing", LeaseID: leaseID})
		if err != nil {
			_ = m.markReplicaUnknown(ctx, in.ReplicaID)
			receipt.State = "unknown"
			return receipt, err
		}
		defer func() {
			outcomeErr := in.Work.Outcome(attempt, receipt, retErr)
			if outcomeErr != nil {
				_ = m.markReplicaUnknown(ctx, in.ReplicaID)
				receipt.State = "unknown"
				retErr = checkoutUnknown(outcomeErr)
			}
		}()
	}
	if err := mkdirNoFollowDirExclusive(m.root, in.ReplicaID, 0700); err != nil {
		_ = m.markReplicaUnknown(ctx, in.ReplicaID)
		receipt.State = "unknown"
		return receipt, checkoutUnknown(err)
	}
	// snapshot.Store.Restore accepts a path rather than a directory handle. Re-
	// validate the newly created directory immediately before handing it to the
	// provider, then validate it again below before trusting the restored data.
	// A concurrent replacement therefore becomes an unknown outcome instead of
	// being reported as a successful materialization.
	if !checkoutPathForID(privatePath, m.root, in.ReplicaID) {
		_ = m.markReplicaUnknown(ctx, in.ReplicaID)
		receipt.State = "unknown"
		return receipt, errs.New(errs.UnknownOutcome, "replica_path_changed", "恢复前 Replica 路径边界无法确认，保留副本待对账")
	}
	work := in.Work
	if work == nil {
		work = &replicaWork{}
	}
	restoreErr := m.snapshots.Restore(ctx, baseline.workspace, baseline.source, privatePath, work)
	if restoreErr != nil {
		_ = m.markReplicaUnknown(ctx, in.ReplicaID)
		receipt.State = "unknown"
		return receipt, checkoutUnknown(restoreErr)
	}
	if !checkoutPathForID(privatePath, m.root, in.ReplicaID) {
		_ = m.markReplicaUnknown(ctx, in.ReplicaID)
		receipt.State = "unknown"
		return receipt, errs.New(errs.UnknownOutcome, "replica_path_changed", "恢复后 Replica 路径边界无法确认，保留副本待对账")
	}
	if err := verifyRestoredRevision(ctx, privatePath, baseline.revision); err != nil {
		_ = m.markReplicaUnknown(ctx, in.ReplicaID)
		receipt.State = "unknown"
		return receipt, err
	}
	excludes, err := decodeExcludes(baseline.excludes, true)
	if err != nil {
		_ = m.markReplicaUnknown(ctx, in.ReplicaID)
		receipt.State = "unknown"
		return receipt, err
	}
	entries, err := scanReplica(privatePath, excludes)
	if err != nil {
		_ = m.markReplicaUnknown(ctx, in.ReplicaID)
		receipt.State = "unknown"
		return receipt, err
	}
	manifestRef := newOpaqueID("manifest_")
	encoded, _ := json.Marshal(entries)
	var materializedAt, leaseExpires time.Time
	if err := m.store.Tx(ctx, func(tx host.Tx) error {
		materializedAt = time.Now().UTC().Truncate(time.Millisecond)
		leaseExpires = materializedAt.Add(replicaLeaseTTL)
		if _, err := tx.ExecContext(ctx, `INSERT INTO p_filesystem_replica_manifest(ref,replica,baseline,entries,created_at) VALUES(?,?,?,?,?)`, manifestRef, in.ReplicaID, in.BaselineID, string(encoded), time.Now().UTC().UnixMilli()); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE p_filesystem_replica SET state='materialized',baseline_manifest_ref=?,manifest_ref=?,verified_source_revision=?,lease_id=?,lease_expires_at=?,materialized_at=?,version=version+1 WHERE id=? AND state='materializing' AND lease_id=? AND lease_expires_at>?`, manifestRef, manifestRef, baseline.revision, leaseID, leaseExpires.UnixMilli(), materializedAt.UnixMilli(), in.ReplicaID, leaseID, materializedAt.UnixMilli())
		if err != nil {
			return err
		}
		rows, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if rows != 1 {
			return errs.New(errs.Conflict, "replica_state_changed", "Replica 状态在物化期间已改变")
		}
		leaseResult, err := tx.ExecContext(ctx, `UPDATE p_filesystem_replica_lease SET expires_at=?,renewed_at=? WHERE id=? AND replica=? AND owner=? AND released_at IS NULL AND expires_at>?`, leaseExpires.UnixMilli(), materializedAt.UnixMilli(), leaseID, in.ReplicaID, in.Owner, materializedAt.UnixMilli())
		if err != nil {
			return err
		}
		leaseRows, err := leaseResult.RowsAffected()
		if err != nil {
			return err
		}
		if leaseRows != 1 {
			return errs.New(errs.Conflict, "replica_lease_lost", "Replica lease 在物化期间已改变")
		}
		if err := syncCoreMaterialized(ctx, tx, in.ReplicaID, in.Owner, manifestRef, manifestRef, leaseID, materializedAt, leaseExpires); err != nil {
			return err
		}
		if in.CheckoutID != "" {
			var matched int
			err := tx.QueryRowContext(ctx, `SELECT 1 FROM p_filesystem_checkout WHERE id=? AND workspace=? AND snapshot=? AND requester=? AND method='restic_restore' AND base_source_revision=? AND released_at IS NULL AND replica_id=?`, in.CheckoutID, baseline.workspace, baseline.source, in.Owner, baseline.revision, in.ReplicaID).Scan(&matched)
			if errors.Is(err, sql.ErrNoRows) {
				return errs.New(errs.Conflict, "checkout_replica_binding_changed", "取件与 Replica 绑定已改变")
			}
			return err
		}
		return nil
	}); err != nil {
		_ = m.markReplicaUnknown(ctx, in.ReplicaID)
		receipt.State = "unknown"
		return receipt, errs.Wrap(err, errs.UnknownOutcome, "replica_materialize_persist_unknown", "Replica 已恢复但状态无法确认")
	}
	return replica.ReplicaReceipt{ReplicaID: in.ReplicaID, BaselineID: in.BaselineID, Owner: in.Owner, Provider: materializerProvider, Materializer: materializerRole, PathRef: pathRef, Handle: pathRef, State: "materialized", LeaseID: leaseID, MaterializedAt: materializedAt}, nil
}

// Inspect 对账 Replica 当前状态和基线清单，不返回宿主路径。
func (m *CheckoutManager) Inspect(ctx context.Context, in replica.InspectInput) (replica.InspectReceipt, error) {
	r, privatePath, err := m.replicaRow(ctx, in.ReplicaID, in.Owner)
	if err != nil {
		return replica.InspectReceipt{}, err
	}
	if r.state == "released" {
		// Cleanup deliberately removes the provider directory after the
		// lifecycle CAS. Reconciliation and retry must still be able to
		// inspect/release this terminal row when the checkout release response
		// was lost or the directory was already removed.
		return replica.InspectReceipt{ReplicaID: r.id, BaselineID: r.baselineID, Owner: r.owner, Provider: r.provider, PathRef: r.pathRef, Handle: r.pathRef, State: r.state, LeaseID: r.leaseID, ManifestRef: r.manifestRef}, nil
	}
	excludes, err := m.replicaExcludes(ctx, r.baselineID, true)
	if err != nil {
		return replica.InspectReceipt{}, err
	}
	current, err := scanReplica(privatePath, excludes)
	if err != nil {
		return replica.InspectReceipt{}, err
	}
	baseEntries, err := m.replicaBaselineEntries(ctx, r)
	if err != nil {
		return replica.InspectReceipt{}, err
	}
	return replica.InspectReceipt{ReplicaID: r.id, BaselineID: r.baselineID, Owner: r.owner, Provider: r.provider, PathRef: r.pathRef, Handle: r.pathRef, State: r.state, LeaseID: r.leaseID, ManifestRef: r.manifestRef, Dirty: !manifestEqual(baseEntries, current)}, nil
}

// CaptureDelta 比较当前受控目录与不可变基线，生成中性的 ChangeSet。
func (m *CheckoutManager) CaptureDelta(ctx context.Context, in replica.CaptureDeltaInput) (receipt replica.DeltaReceipt, retErr error) {
	if err := validateCaptureInput(in); err != nil {
		return replica.DeltaReceipt{}, err
	}
	r, privatePath, err := m.replicaRow(ctx, in.ReplicaID, in.Owner)
	if err != nil {
		return replica.DeltaReceipt{}, err
	}
	if r.baselineID != in.BaselineID {
		return replica.DeltaReceipt{}, errs.New(errs.Conflict, "replica_baseline_changed", "Replica 基线已变化，拒绝偷偷重置")
	}
	if r.state == "unknown" || r.state == "released" || r.state == "retained" {
		return replica.DeltaReceipt{}, errs.New(errs.Precondition, "replica_not_writable", "Replica 已释放或结果未知，不能继续捕获")
	}
	if r.leaseID == "" || r.leaseExpiry <= time.Now().UTC().UnixMilli() {
		return replica.DeltaReceipt{}, errs.New(errs.Conflict, "replica_lease_lost", "Replica lease 已过期，不能继续写入")
	}
	baselineRevision, err := m.verifiedReplicaRevision(ctx, r)
	if err != nil {
		return replica.DeltaReceipt{}, err
	}
	if m.sourceRevision == nil {
		return replica.DeltaReceipt{}, errs.New(errs.Unavailable, "replica_source_revision_unavailable", "Workspace authority revision 尚未完成可信装配，拒绝捕获改动")
	}
	workRef, workErr := resolveReplicaWorkRef(r.workRef, in.WorkRef, in.Work)
	if workErr != nil {
		return replica.DeltaReceipt{}, workErr
	}
	claimed := false
	if in.Work != nil {
		attempt, intentErr := in.Work.Intent("filesystem.replica.capture_delta", replica.DeltaReceipt{ReplicaID: r.id, BaselineID: r.baselineID, Provider: r.provider})
		if intentErr != nil {
			return replica.DeltaReceipt{}, intentErr
		}
		defer func() {
			outcomeErr := in.Work.Outcome(attempt, receipt, retErr)
			if outcomeErr != nil {
				// An Outcome failure before the provider successfully claims the
				// Replica cannot make the Replica state unknown: the CAS below
				// has not run and the row remains materialized. Only a claimed
				// operation may have left an external side effect to reconcile.
				if claimed {
					_ = m.markReplicaUnknown(ctx, r.id)
				}
				retErr = checkoutUnknown(outcomeErr)
			}
		}()
	}
	_ = workRef // workRef is checked against the persisted owner binding above.
	if err := m.store.Tx(ctx, func(tx host.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE p_filesystem_replica SET state='capturing',version=version+1 WHERE id=? AND owner=? AND state='materialized' AND lease_id=? AND lease_expires_at>?`, r.id, in.Owner, r.leaseID, time.Now().UTC().UnixMilli())
		if err != nil {
			return err
		}
		rows, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if rows != 1 {
			return errs.New(errs.Conflict, "replica_state_changed", "Replica 已被其他捕获操作占用")
		}
		return beginCoreCapture(ctx, tx, r.id, in.Owner, r.leaseID)
	}); err != nil {
		return replica.DeltaReceipt{}, errs.Wrap(err, errs.Conflict, "replica_state_changed", "Replica 已被其他捕获操作占用")
	} else {
		claimed = true
	}
	defer func() {
		if claimed && retErr != nil {
			failure := errs.Normalize(retErr)
			if failure != nil && failure.Reason == "replica_source_changed" {
				// Source-version conflicts are an expected reconcile boundary. The
				// directory remains writable and must not be stranded in capturing.
				if restoreErr := m.restoreCaptureState(ctx, r); restoreErr != nil {
					_ = m.markReplicaUnknown(ctx, r.id)
					retErr = checkoutUnknown(restoreErr)
				}
			} else {
				_ = m.markReplicaUnknown(ctx, r.id)
			}
		}
	}()
	currentRevision, revisionErr := m.sourceRevision(ctx, r.workspace)
	if revisionErr != nil {
		return replica.DeltaReceipt{}, errs.Wrap(revisionErr, errs.Unavailable, "replica_source_revision_unavailable", "无法读取 Workspace 当前 revision")
	}
	if currentRevision == "" {
		return replica.DeltaReceipt{}, errs.New(errs.Unavailable, "replica_source_revision_unavailable", "Workspace revision 不完整，拒绝捕获改动")
	}
	if baselineRevision != currentRevision {
		return replica.DeltaReceipt{}, errs.New(errs.Conflict, "replica_source_changed", "Workspace 源版本已变化，保留当前 Replica 改动")
	}
	excludes, err := m.replicaExcludes(ctx, in.BaselineID, !in.IncludeBuildOutputs)
	if err != nil {
		return replica.DeltaReceipt{}, err
	}
	current, err := scanReplica(privatePath, excludes)
	if err != nil {
		return replica.DeltaReceipt{}, err
	}
	baseEntries, err := m.replicaBaselineEntries(ctx, r)
	if err != nil {
		return replica.DeltaReceipt{}, err
	}
	changed, deleted := diffManifest(baseEntries, current)
	if r.manifestRef != "" {
		previous, previousErr := m.manifestEntries(ctx, r.manifestRef)
		if previousErr != nil {
			return replica.DeltaReceipt{}, errs.Wrap(previousErr, errs.Unavailable, "replica_manifest_unavailable", "无法读取 Replica 上次清单")
		}
		if manifestEqual(previous, current) {
			if err := m.store.Tx(ctx, func(tx host.Tx) error {
				result, err := tx.ExecContext(ctx, `UPDATE p_filesystem_replica SET state='materialized',version=version+1 WHERE id=? AND owner=? AND state='capturing' AND lease_id=? AND lease_expires_at>?`, r.id, in.Owner, r.leaseID, time.Now().UTC().UnixMilli())
				if err != nil {
					return err
				}
				rows, err := result.RowsAffected()
				if err != nil {
					return err
				}
				if rows != 1 {
					return errs.New(errs.Conflict, "replica_state_changed", "Replica 状态在捕获期间已改变")
				}
				return endCoreCapture(ctx, tx, r.id, in.Owner, r.leaseID, r.manifestRef)
			}); err != nil {
				return replica.DeltaReceipt{}, errs.Wrap(err, errs.UnknownOutcome, "replica_delta_persist_unknown", "改动集状态无法确认")
			}
			return replica.DeltaReceipt{ReplicaID: r.id, BaselineID: r.baselineID, Provider: r.provider, Changed: changed, Deleted: deleted, ManifestRef: r.manifestRef, Exclusions: excludes, CapturedAt: time.Now().UTC()}, nil
		}
	}
	for i := range changed {
		if changed[i].Kind != "file" {
			continue
		}
		ref, err := m.copyReplicaArtifact(ctx, r.id, privatePath, changed[i].Path, changed[i].Size, changed[i].Digest)
		if err != nil {
			return replica.DeltaReceipt{}, err
		}
		changed[i].Artifact = &ref
		changed[i].ArtifactRef = &ref
		changed[i].ContentRef = ref.Ref
	}
	manifestRef := newOpaqueID("manifest_")
	deltaRef := newOpaqueID("art_")
	encodedManifest, _ := json.Marshal(current)
	changeSet := replica.ChangeSet{BaselineRef: r.baselineID, Changed: changed, Deleted: deleted, Exclusions: excludes}
	encodedDelta, _ := json.Marshal(changeSet)
	deltaPath := filepath.Join(m.root, "artifacts", r.id, deltaRef)
	if !artifactRootSecure(m.root) {
		return replica.DeltaReceipt{}, errs.New(errs.PermissionDenied, "replica_artifact_path_untrusted", "改动集引用根目录边界已改变")
	}
	if err := ensureArtifactDir(filepath.Join(m.root, "artifacts", r.id), m.root, r.id); err != nil {
		return replica.DeltaReceipt{}, errs.Wrap(err, errs.Unavailable, "replica_artifact_unavailable", "无法准备改动集引用")
	}
	if !artifactPathSecure(deltaPath, m.root, r.id, deltaRef) {
		return replica.DeltaReceipt{}, errs.New(errs.PermissionDenied, "replica_artifact_path_untrusted", "改动集引用路径边界已改变")
	}
	if _, err := os.Lstat(deltaPath); err == nil {
		return replica.DeltaReceipt{}, errs.New(errs.Conflict, "replica_artifact_exists", "改动集引用路径已有数据，禁止覆盖")
	} else if !errors.Is(err, os.ErrNotExist) {
		return replica.DeltaReceipt{}, errs.Wrap(err, errs.Unavailable, "replica_artifact_unavailable", "无法检查改动集引用路径")
	}
	deltaFile, err := openNoFollowPath(m.root, filepath.Join("artifacts", r.id, deltaRef), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return replica.DeltaReceipt{}, errs.Wrap(err, errs.Unavailable, "replica_artifact_unavailable", "无法写入改动集引用")
	}
	_, writeErr := deltaFile.Write(encodedDelta)
	closeErr := deltaFile.Close()
	if writeErr != nil || closeErr != nil {
		_ = removeNoFollowPath(m.root, filepath.Join("artifacts", r.id, deltaRef))
		return replica.DeltaReceipt{}, errs.Wrap(errors.Join(writeErr, closeErr), errs.Unavailable, "replica_artifact_unavailable", "无法写入改动集引用")
	}
	if !artifactRootSecure(m.root) {
		return replica.DeltaReceipt{}, errs.New(errs.UnknownOutcome, "replica_artifact_path_changed", "改动集引用根目录在写入后无法确认")
	}
	if info, err := os.Lstat(deltaPath); err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		_ = removeNoFollowPath(m.root, filepath.Join("artifacts", r.id, deltaRef))
		return replica.DeltaReceipt{}, errs.New(errs.UnknownOutcome, "replica_artifact_path_changed", "改动集引用路径在写入后无法确认")
	}
	if err := m.store.Tx(ctx, func(tx host.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO p_filesystem_replica_manifest(ref,replica,baseline,entries,created_at) VALUES(?,?,?,?,?)`, manifestRef, r.id, r.baselineID, string(encodedManifest), time.Now().UTC().UnixMilli()); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO p_filesystem_replica_artifact(ref,replica,kind,path,size,created_at) VALUES(?,?,?,?,?,?)`, deltaRef, r.id, "change_set", deltaPath, len(encodedDelta), time.Now().UTC().UnixMilli()); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE p_filesystem_replica SET state='materialized',manifest_ref=?,delta_ref=?,version=version+1 WHERE id=? AND owner=? AND state='capturing' AND lease_id=? AND lease_expires_at>?`, manifestRef, deltaRef, r.id, in.Owner, r.leaseID, time.Now().UTC().UnixMilli())
		if err != nil {
			return err
		}
		rows, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if rows != 1 {
			return errs.New(errs.Conflict, "replica_state_changed", "Replica 状态在捕获期间已改变")
		}
		if err := syncCoreCapture(ctx, tx, r.id, in.Owner, r.leaseID, manifestRef, deltaRef, changed, int64(len(encodedDelta))); err != nil {
			return err
		}
		return nil
	}); err != nil {
		return replica.DeltaReceipt{}, errs.Wrap(err, errs.UnknownOutcome, "replica_delta_persist_unknown", "改动集已可能写入但状态无法确认")
	}
	var size int64
	for _, item := range changed {
		if item.Kind == "file" {
			size += item.Size
		}
	}
	return replica.DeltaReceipt{ReplicaID: r.id, BaselineID: r.baselineID, Provider: r.provider, Changed: changed, Deleted: deleted, ManifestRef: manifestRef, ArtifactRef: &replica.ArtifactRef{Ref: deltaRef, Kind: "change_set", Size: int64(len(encodedDelta))}, SizeBytes: size, Exclusions: excludes, CapturedAt: time.Now().UTC()}, nil
}

func (m *CheckoutManager) restoreCaptureState(ctx context.Context, r replicaRowData) error {
	return m.store.Tx(ctx, func(tx host.Tx) error {
		now := time.Now().UTC().UnixMilli()
		result, err := tx.ExecContext(ctx, `UPDATE p_filesystem_replica SET state='materialized',version=version+1 WHERE id=? AND owner=? AND state='capturing' AND lease_id=? AND lease_expires_at>?`, r.id, r.owner, r.leaseID, now)
		if err != nil {
			return err
		}
		if rows, rowsErr := result.RowsAffected(); rowsErr != nil || rows != 1 {
			if rowsErr != nil {
				return rowsErr
			}
			return errs.New(errs.Conflict, "replica_state_changed", "Replica 捕获状态已改变")
		}
		return endCoreCapture(ctx, tx, r.id, r.owner, r.leaseID, r.manifestRef)
	})
}

// CollectDelta is an alias for the role wording used by older callers.
func (m *CheckoutManager) CollectDelta(ctx context.Context, in replica.CaptureDeltaInput) (replica.DeltaReceipt, error) {
	return m.CaptureDelta(ctx, in)
}

// Release 先核对 owner、基线和未捕获改动，再标记 provider 私有记录；当前
// 兼容 provider 按既有 checkout 语义保留宿主副本，Cleanup 才会尝试删除。
func (m *CheckoutManager) ReleaseReplica(ctx context.Context, in replica.ReleaseInput) (receipt replica.ReleaseReceipt, retErr error) {
	if err := validateReleaseInput(in); err != nil {
		return replica.ReleaseReceipt{}, err
	}
	r, privatePath, err := m.replicaRow(ctx, in.ReplicaID, in.Owner)
	if err != nil {
		return replica.ReleaseReceipt{}, err
	}
	if r.state == "unknown" {
		return replica.ReleaseReceipt{}, errs.New(errs.UnknownOutcome, "replica_state_unknown", "Replica 结果未知，必须先完成对账")
	}
	if r.state == "released" {
		if in.Disposition != "discard" {
			return replica.ReleaseReceipt{}, errs.New(errs.Conflict, "replica_state_changed", "已释放 Replica 只能使用 discard 幂等重试")
		}
		if in.ExpectedBaseline != "" && in.ExpectedBaseline != r.baselineID {
			return replica.ReleaseReceipt{}, errs.New(errs.Conflict, "replica_baseline_changed", "释放时基线与预期不一致")
		}
		return replica.ReleaseReceipt{ReplicaID: in.ReplicaID, State: "released", DeltaRef: r.deltaRef, ReleasedAt: time.Now().UTC()}, nil
	}
	if r.state == "retained" {
		if in.Disposition != "discard" && in.Disposition != "retain" {
			return replica.ReleaseReceipt{}, errs.New(errs.InvalidInput, "replica_disposition_invalid", "保留状态的 Replica 只能指定 discard 或 retain")
		}
		if in.ExpectedBaseline != "" && in.ExpectedBaseline != r.baselineID {
			return replica.ReleaseReceipt{}, errs.New(errs.Conflict, "replica_baseline_changed", "释放时基线与预期不一致")
		}
		if in.Disposition == "retain" {
			return replica.ReleaseReceipt{ReplicaID: in.ReplicaID, State: "retained", DeltaRef: r.deltaRef, ReleasedAt: time.Now().UTC()}, nil
		}
		inspect, inspectErr := m.Inspect(ctx, replica.InspectInput{ReplicaID: in.ReplicaID, Owner: in.Owner})
		if inspectErr != nil {
			return replica.ReleaseReceipt{}, inspectErr
		}
		if inspect.Dirty {
			return replica.ReleaseReceipt{}, errs.New(errs.Conflict, "replica_dirty", "保留 Replica 在捕获后出现未登记改动，不能静默丢弃")
		}
		now := time.Now().UTC()
		if err := m.store.Tx(ctx, func(tx host.Tx) error {
			result, err := tx.ExecContext(ctx, `UPDATE p_filesystem_replica SET state='released',released_at=?,version=version+1 WHERE id=? AND owner=? AND state='retained' AND released_at IS NOT NULL`, now.UnixMilli(), r.id, in.Owner)
			if err != nil {
				return err
			}
			if rows, rowsErr := result.RowsAffected(); rowsErr != nil || rows != 1 {
				if rowsErr != nil {
					return rowsErr
				}
				return errs.New(errs.Conflict, "replica_state_changed", "Replica 保留状态已改变")
			}
			return syncCoreRetainedRelease(ctx, tx, r.id, in.Owner, now)
		}); err != nil {
			return replica.ReleaseReceipt{}, errs.Wrap(err, errs.UnknownOutcome, "replica_release_unknown", "Replica 释放结果无法确认")
		}
		return replica.ReleaseReceipt{ReplicaID: in.ReplicaID, State: "released", DeltaRef: r.deltaRef, ReleasedAt: now}, nil
	}
	if r.state != "materialized" {
		return replica.ReleaseReceipt{}, errs.New(errs.Conflict, "replica_state_changed", "Replica 正在执行其他操作，不能释放")
	}
	if r.leaseID == "" || r.leaseExpiry <= time.Now().UTC().UnixMilli() {
		return replica.ReleaseReceipt{}, errs.New(errs.Conflict, "replica_lease_lost", "Replica lease 已过期，不能直接释放")
	}
	workRef, workErr := resolveReplicaWorkRef(r.workRef, in.WorkRef, in.Work)
	if workErr != nil {
		return replica.ReleaseReceipt{}, workErr
	}
	_ = workRef
	if in.Work != nil {
		attempt, intentErr := in.Work.Intent("filesystem.replica.release", replica.ReleaseReceipt{ReplicaID: r.id, State: r.state})
		if intentErr != nil {
			return replica.ReleaseReceipt{}, intentErr
		}
		defer func() {
			outcomeErr := in.Work.Outcome(attempt, receipt, retErr)
			if outcomeErr != nil {
				retErr = checkoutUnknown(outcomeErr)
			}
		}()
	}
	if in.ExpectedBaseline != "" && in.ExpectedBaseline != r.baselineID {
		return replica.ReleaseReceipt{}, errs.New(errs.Conflict, "replica_baseline_changed", "释放时基线与预期不一致")
	}
	inspect, inspectErr := m.Inspect(ctx, replica.InspectInput{ReplicaID: in.ReplicaID, Owner: in.Owner})
	if inspectErr != nil {
		return replica.ReleaseReceipt{}, inspectErr
	}
	deltaRef := r.deltaRef
	if inspect.Dirty {
		switch in.Disposition {
		case "capture_delta":
			delta, captureErr := m.CaptureDelta(ctx, replica.CaptureDeltaInput{ReplicaID: in.ReplicaID, BaselineID: r.baselineID, Owner: in.Owner, WorkRef: workRef})
			if captureErr != nil {
				return replica.ReleaseReceipt{}, captureErr
			}
			if delta.ArtifactRef != nil {
				deltaRef = delta.ArtifactRef.Ref
			}
		case "discard":
			return replica.ReleaseReceipt{}, errs.New(errs.Conflict, "replica_dirty", "存在未捕获改动，不能静默丢弃")
		case "retain":
		default:
			return replica.ReleaseReceipt{}, errs.New(errs.InvalidInput, "replica_disposition_invalid", "释放必须指定 capture_delta、discard 或 retain")
		}
	}
	state := "released"
	if in.Disposition == "retain" {
		state = "retained"
	}
	now := time.Now().UTC()
	if err := m.store.Tx(ctx, func(tx host.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE p_filesystem_replica SET state=?,released_at=?,lease_id=NULL,lease_expires_at=NULL,delta_ref=coalesce(?,delta_ref),version=version+1 WHERE id=? AND owner=? AND released_at IS NULL AND state='materialized' AND lease_id=? AND lease_expires_at>?`, state, now.UnixMilli(), nullIfEmpty(deltaRef), r.id, in.Owner, r.leaseID, now.UnixMilli())
		if err != nil {
			return err
		}
		rows, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if rows != 1 {
			return errs.New(errs.Conflict, "replica_state_changed", "Replica 状态在释放期间已改变")
		}
		leaseResult, err := tx.ExecContext(ctx, `UPDATE p_filesystem_replica_lease SET released_at=? WHERE id=? AND replica=? AND owner=? AND released_at IS NULL`, now.UnixMilli(), r.leaseID, r.id, in.Owner)
		if err != nil {
			return err
		}
		leaseRows, err := leaseResult.RowsAffected()
		if err != nil {
			return err
		}
		if leaseRows != 1 {
			return errs.New(errs.Conflict, "replica_lease_lost", "Replica lease 在释放期间已改变")
		}
		return syncCoreRelease(ctx, tx, r.id, in.Owner, r.leaseID, state, deltaRef, now)
	}); err != nil {
		return replica.ReleaseReceipt{}, errs.Wrap(err, errs.UnknownOutcome, "replica_release_unknown", "Replica 释放结果无法确认")
	}
	_ = privatePath // 保留目录，Cleanup 在后续安全窗口执行。
	return replica.ReleaseReceipt{ReplicaID: in.ReplicaID, State: state, DeltaRef: deltaRef, ReleasedAt: now}, nil
}

// ResticManifestMaterializer adapts CheckoutManager to the replica role while
// preserving CheckoutManager.Release's legacy checkout API.
type ResticManifestMaterializer struct{ *CheckoutManager }

// ResticMaterializer is the concise compatibility name used by callers.
type ResticMaterializer = ResticManifestMaterializer

// ReplicaBinding is the trusted lifecycle projection used by Agent
// completion. It contains no host path and is empty when a checkout has no
// associated Replica.
type ReplicaBinding struct {
	ReplicaID, BaselineID, Owner, LeaseID, State string
}

// ReplicaBindingForCheckout resolves a provider-owned Replica already bound
// to a checkout. The caller must still authenticate the returned Owner before
// using it for release.
func (m *CheckoutManager) ReplicaBindingForCheckout(ctx context.Context, checkoutID string) (ReplicaBinding, error) {
	if !validOpaqueID(checkoutID, "co_") {
		return ReplicaBinding{}, errs.New(errs.InvalidInput, "checkout_id_invalid", "需要完整取件编号")
	}
	var binding ReplicaBinding
	var state, checkoutWorkspace, checkoutSnapshot, checkoutRequester, checkoutMethod, baselineWorkspace, baselineSource, baselineRevision, verifiedRevision string
	var checkoutRevision sql.NullString
	var checkoutVersion sql.NullInt64
	var expires int64
	err := m.store.DB().QueryRowContext(ctx, `SELECT r.id,r.baseline_id,r.owner,r.state,coalesce(l.id,''),coalesce(l.expires_at,0),c.workspace,c.snapshot,c.requester,c.method,c.base_source_revision,c.base_resource_version,b.workspace,b.source_ref,b.revision,coalesce(r.verified_source_revision,'') FROM p_filesystem_checkout c JOIN p_filesystem_replica r ON r.id=c.replica_id JOIN p_filesystem_replica_baseline b ON b.id=r.baseline_id LEFT JOIN p_filesystem_replica_lease l ON l.replica=r.id AND l.owner=r.owner AND l.released_at IS NULL WHERE c.id=? AND c.released_at IS NULL`, checkoutID).Scan(&binding.ReplicaID, &binding.BaselineID, &binding.Owner, &state, &binding.LeaseID, &expires, &checkoutWorkspace, &checkoutSnapshot, &checkoutRequester, &checkoutMethod, &checkoutRevision, &checkoutVersion, &baselineWorkspace, &baselineSource, &baselineRevision, &verifiedRevision)
	if errors.Is(err, sql.ErrNoRows) {
		return ReplicaBinding{}, nil
	}
	if err != nil {
		return ReplicaBinding{}, errs.Wrap(err, errs.Unavailable, "replica_binding_unavailable", "无法读取取件绑定的 Replica")
	}
	binding.State = state
	if checkoutWorkspace != baselineWorkspace || checkoutSnapshot != baselineSource || checkoutRequester != binding.Owner {
		return binding, errs.New(errs.PermissionDenied, "checkout_replica_binding_invalid", "取件工作区、快照或 owner 与 Replica 基线不一致")
	}
	if checkoutMethod != "restic_restore" {
		return binding, errs.New(errs.Precondition, "checkout_method_unsupported", "Replica 只能绑定已确认的 restic_restore 取件副本")
	}
	now := time.Now().UTC().UnixMilli()
	if state == "unknown" || ((state == "materializing" || state == "capturing") && expires <= now) {
		return binding, errs.New(errs.UnknownOutcome, "replica_state_unknown", "取件绑定的 Replica 需要先完成对账")
	}
	if state == "materializing" || state == "capturing" {
		return binding, errs.New(errs.Conflict, "replica_in_progress", "取件绑定的 Replica 正在由既有操作处理")
	}
	if state != "materialized" || binding.LeaseID == "" || expires <= now {
		return binding, errs.New(errs.Conflict, "replica_lease_lost", "取件绑定的 Replica lease 已失效")
	}
	if verifiedRevision == "" || verifiedRevision != baselineRevision {
		return binding, errs.New(errs.Conflict, "replica_snapshot_unverified", "Replica 缺少固定快照恢复核验，请准备新副本")
	}
	if !checkoutRevision.Valid || checkoutRevision.String != baselineRevision || !checkoutVersion.Valid {
		return binding, errs.New(errs.Conflict, "replica_checkout_baseline_mismatch", "取件登记的基线版本与 Replica 基线不一致，请重新准备取件")
	}
	if err := m.requireSnapshotRevision(ctx, baselineWorkspace, baselineSource, baselineRevision); err != nil {
		return binding, err
	}
	if err := m.verifyCoreMaterialized(ctx, binding.ReplicaID, binding.Owner, binding.BaselineID, binding.LeaseID); err != nil {
		return binding, errs.Wrap(err, errs.Conflict, "replica_binding_reconcile_required", "取件绑定的 Replica Core mirror 需要先对账")
	}
	return binding, nil
}

// ReplicaBindingForWork resolves a provider Replica claimed by a trusted
// Start Work before the Agent thread could persist its binding. Ambiguous or
// provider-mismatched rows return no cleanup capability and must be reconciled
// before recovery can release anything.
func (m *CheckoutManager) ReplicaBindingForWork(ctx context.Context, workRef, workspace, owner string) (ReplicaBinding, error) {
	if !validWorkRef(workRef) {
		return ReplicaBinding{}, errs.New(errs.InvalidInput, "replica_work_invalid", "需要完整启动 Work 编号")
	}
	if workspace == "" || owner == "" {
		return ReplicaBinding{}, errs.New(errs.InvalidInput, "replica_binding_invalid", "启动 Work 绑定需要 workspace 与 owner")
	}
	rows, err := m.store.DB().QueryContext(ctx, `SELECT id,baseline_id,workspace,owner,state,coalesce(lease_id,''),provider,materializer,mode FROM p_filesystem_replica WHERE work_ref=? ORDER BY created_at,id LIMIT 2`, workRef)
	if err != nil {
		return ReplicaBinding{}, errs.Wrap(err, errs.Unavailable, "replica_binding_unavailable", "无法读取启动 Work 绑定的 Replica")
	}
	defer rows.Close()
	var binding ReplicaBinding
	var state, provider, materializer, mode string
	var bindingWorkspace string
	count := 0
	for rows.Next() {
		count++
		var candidate ReplicaBinding
		var rowWorkspace string
		if scanErr := rows.Scan(&candidate.ReplicaID, &candidate.BaselineID, &rowWorkspace, &candidate.Owner, &state, &candidate.LeaseID, &provider, &materializer, &mode); scanErr != nil {
			return ReplicaBinding{}, errs.Wrap(scanErr, errs.Unavailable, "replica_binding_unavailable", "无法读取启动 Work 绑定的 Replica")
		}
		if count == 1 {
			binding = candidate
			binding.State = state
			bindingWorkspace = rowWorkspace
		}
	}
	if err := rows.Err(); err != nil {
		return ReplicaBinding{}, errs.Wrap(err, errs.Unavailable, "replica_binding_unavailable", "无法读取启动 Work 绑定的 Replica")
	}
	if count == 0 {
		return ReplicaBinding{}, nil
	}
	if count > 1 {
		// Do not return one row as a cleanup capability. The caller must
		// reconcile the complete set before either row may be released.
		return ReplicaBinding{}, errs.New(errs.Conflict, "replica_work_binding_ambiguous", "启动 Work 绑定了多个活动 Replica，必须先对账")
	}
	if bindingWorkspace != workspace || binding.Owner != owner {
		return ReplicaBinding{}, errs.New(errs.Conflict, "replica_binding_scope_mismatch", "启动 Work 绑定的 Replica 不属于当前 workspace 或 owner")
	}
	if provider != materializerProvider || materializer != materializerRole || mode != materializerMode {
		return ReplicaBinding{}, errs.New(errs.Conflict, "replica_binding_provider_mismatch", "启动 Work 绑定了不同 provider 或物化模式")
	}
	if binding.ReplicaID == "" || binding.BaselineID == "" || binding.Owner == "" || (state != "materialized" && state != "materializing" && state != "unknown" && state != "retained" && state != "released") {
		return ReplicaBinding{}, errs.New(errs.UnknownOutcome, "replica_binding_invalid", "启动 Work 的 Replica 绑定状态无法确认")
	}
	return binding, nil
}

// VerifyReplicaState checks the private/Core mirror and lease before or after
// a lifecycle action. It is the narrow facade used by trusted Agent cleanup;
// callers must not treat a provider receipt as Core confirmation.
func (m *CheckoutManager) VerifyReplicaState(ctx context.Context, replicaID, owner, baselineID, expected string) error {
	if !validOpaqueID(replicaID, "rep_") || owner == "" {
		return errs.New(errs.InvalidInput, "replica_binding_invalid", "Replica mirror 核对需要有效编号与 owner")
	}
	var pState, pOwner, pBaseline, pProvider, pMaterializer, pMode, pCandidate string
	var pVersion int64
	var pLease string
	var pExpires int64
	err := m.store.DB().QueryRowContext(ctx, `SELECT state,owner,baseline_id,provider,materializer,mode,coalesce(candidate_ref,''),version,coalesce(lease_id,''),coalesce(lease_expires_at,0) FROM p_filesystem_replica WHERE id=?`, replicaID).Scan(&pState, &pOwner, &pBaseline, &pProvider, &pMaterializer, &pMode, &pCandidate, &pVersion, &pLease, &pExpires)
	if err != nil {
		return errs.Wrap(err, errs.UnknownOutcome, "replica_mirror_unknown", "无法核对 provider Replica 状态")
	}
	if pOwner != owner || pProvider != materializerProvider || pMaterializer != materializerRole || pMode != materializerMode || (baselineID != "" && pBaseline != baselineID) || pState != expected {
		return errs.New(errs.UnknownOutcome, "replica_mirror_mismatch", "provider Replica 状态与预期不一致")
	}
	coreReady, err := coreReplicaSchema(ctx, m.store.DB())
	if err != nil || !coreReady {
		if err != nil {
			return err
		}
		return errs.New(errs.UnknownOutcome, "replica_core_state_unknown", "Core Replica mirror 不可用")
	}
	var cState, cOwner, cBaseline, cProvider, cMaterializer, cMode, cCandidate string
	var cVersion int64
	if err := m.store.DB().QueryRowContext(ctx, `SELECT state,owner,baseline_id,provider,materializer,mode,coalesce(candidate_ref,''),version FROM res_replica WHERE id=?`, replicaID).Scan(&cState, &cOwner, &cBaseline, &cProvider, &cMaterializer, &cMode, &cCandidate, &cVersion); err != nil {
		return errs.Wrap(err, errs.UnknownOutcome, "replica_core_state_unknown", "无法核对 Core Replica 状态")
	}
	// Core owns candidate_ref/version updates after candidate submission. They
	// intentionally need not mirror provider-private counters; lifecycle state,
	// owner and baseline are the shared CAS facts.
	if cState != expected || cOwner != owner || cProvider != pProvider || cMaterializer != pMaterializer || cMode != pMode || cBaseline != pBaseline || cVersion < 1 || pVersion < 1 {
		return errs.New(errs.UnknownOutcome, "replica_core_state_unknown", "Core 与 provider Replica mirror 不一致")
	}
	var pActive, cActive int
	now := time.Now().UTC().UnixMilli()
	if err := m.store.DB().QueryRowContext(ctx, `SELECT count(*) FROM p_filesystem_replica_lease WHERE replica=? AND owner=? AND released_at IS NULL AND expires_at>?`, replicaID, owner, now).Scan(&pActive); err != nil {
		return errs.Wrap(err, errs.UnknownOutcome, "replica_lease_unknown", "无法核对 provider Replica lease")
	}
	if err := m.store.DB().QueryRowContext(ctx, `SELECT count(*) FROM res_replica_lease WHERE replica=? AND owner=? AND released_at IS NULL AND expires_at>?`, replicaID, owner, now).Scan(&cActive); err != nil {
		return errs.Wrap(err, errs.UnknownOutcome, "replica_lease_unknown", "无法核对 Core Replica lease")
	}
	var cLease, cLeaseOwner string
	var cExpires int64
	if err := m.store.DB().QueryRowContext(ctx, `SELECT id,owner,expires_at FROM res_replica_lease WHERE replica=? AND released_at IS NULL ORDER BY expires_at DESC LIMIT 1`, replicaID).Scan(&cLease, &cLeaseOwner, &cExpires); errors.Is(err, sql.ErrNoRows) {
		cLease = ""
	} else if err != nil {
		return errs.Wrap(err, errs.UnknownOutcome, "replica_lease_unknown", "无法读取 Core Replica lease")
	}
	if expected == "materialized" && (pActive != 1 || cActive != 1 || pLease == "" || pExpires <= now) {
		return errs.New(errs.UnknownOutcome, "replica_lease_unknown", "Replica active lease 与 Core mirror 不一致")
	}
	if expected == "materialized" && (cLease == "" || cLease != pLease || cLeaseOwner != owner || cExpires <= now) {
		return errs.New(errs.UnknownOutcome, "replica_lease_unknown", "Replica provider/Core lease ID 或 owner 不一致")
	}
	if expected != "materialized" && (pActive != 0 || cActive != 0) {
		return errs.New(errs.UnknownOutcome, "replica_lease_unknown", "Replica 终态仍存在活动 lease")
	}
	return nil
}

// ReplicaHasCandidate reads the Core-owned candidate binding before trusted
// lifecycle cleanup. A child with a submitted candidate must retain its
// Replica; a clean child without one may be discarded.
func (m *CheckoutManager) ReplicaHasCandidate(ctx context.Context, replicaID, owner string) (bool, error) {
	if !validOpaqueID(replicaID, "rep_") || owner == "" {
		return false, errs.New(errs.InvalidInput, "replica_binding_invalid", "Replica candidate 核对需要有效编号与 owner")
	}
	ready, err := coreReplicaSchema(ctx, m.store.DB())
	if err != nil {
		return false, err
	}
	if !ready {
		return false, errs.New(errs.UnknownOutcome, "replica_core_state_unknown", "Core Replica mirror 不可用，禁止决定清理策略")
	}
	var coreOwner, candidateRef string
	if err := m.store.DB().QueryRowContext(ctx, `SELECT owner,coalesce(candidate_ref,'') FROM res_replica WHERE id=?`, replicaID).Scan(&coreOwner, &candidateRef); errors.Is(err, sql.ErrNoRows) {
		return false, errs.New(errs.NotFound, "replica_not_found", "Replica 不存在")
	} else if err != nil {
		return false, errs.Wrap(err, errs.Unavailable, "replica_core_state_unavailable", "无法读取 Core Replica 候选绑定")
	}
	if coreOwner != owner {
		return false, errs.New(errs.PermissionDenied, "replica_owner_required", "只能读取当前 Replica owner 的候选绑定")
	}
	if candidateRef != "" {
		return true, nil
	}
	var count int
	if err := m.store.DB().QueryRowContext(ctx, `SELECT count(*) FROM res_candidate WHERE replica_id=?`, replicaID).Scan(&count); err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return false, nil
		}
		return false, errs.Wrap(err, errs.Unavailable, "replica_candidate_check_failed", "无法检查 Replica 候选引用")
	}
	return count != 0, nil
}

// ReplicaWorkdir resolves the private provider directory for a trusted
// execution binding. It is an internal assembly hook; no path is returned in
// Core records or Agent work intents.
func (m *CheckoutManager) ReplicaWorkdir(ctx context.Context, replicaID, owner, baselineID string) (string, error) {
	r, privatePath, err := m.replicaRow(ctx, replicaID, owner)
	if err != nil {
		return "", err
	}
	if r.baselineID != baselineID || r.state != "materialized" {
		return "", errs.New(errs.Conflict, "replica_not_ready", "Replica 尚未处于可执行的物化状态")
	}
	if _, err := m.verifiedReplicaRevision(ctx, r); err != nil {
		return "", err
	}
	if err := m.VerifyReplicaState(ctx, replicaID, owner, baselineID, "materialized"); err != nil {
		return "", err
	}
	return privatePath, nil
}

// PrepareReplica 使用指定快照的固定源版本为已有取件建立独立副本。
func (m *CheckoutManager) PrepareReplica(ctx context.Context, workspace, snapshot, owner, checkoutID string, w host.WorkHandle) (replica.BaselineReceipt, replica.ReplicaReceipt, error) {
	request := CheckoutRequest{ID: checkoutID, Workspace: workspace, Snapshot: snapshot, Requester: owner}
	if err := validateCheckoutRequest(request); err != nil {
		return replica.BaselineReceipt{}, replica.ReplicaReceipt{}, err
	}
	revision, err := m.boundSnapshotRevision(ctx, workspace, snapshot)
	if err != nil {
		return replica.BaselineReceipt{}, replica.ReplicaReceipt{}, err
	}
	checkout, err := m.record(ctx, checkoutID)
	if errors.Is(err, sql.ErrNoRows) {
		return replica.BaselineReceipt{}, replica.ReplicaReceipt{}, errs.New(errs.NotFound, "checkout_not_found", "Replica 绑定的取件记录不存在")
	}
	if err != nil {
		return replica.BaselineReceipt{}, replica.ReplicaReceipt{}, err
	}
	checkout, err = m.reuse(request, checkout)
	if err != nil {
		return replica.BaselineReceipt{}, replica.ReplicaReceipt{}, err
	}
	return m.prepareReplicaAtRevision(ctx, checkout, revision, w)
}

// NewResticManifestMaterializer builds the provider around an already
// validated CheckoutManager.
func NewResticManifestMaterializer(manager *CheckoutManager) replica.Provider {
	if manager == nil {
		return nil
	}
	return ResticManifestMaterializer{CheckoutManager: manager}
}

func (m ResticManifestMaterializer) Release(ctx context.Context, in replica.ReleaseInput) (replica.ReleaseReceipt, error) {
	return m.ReleaseReplica(ctx, in)
}

// Materializer returns the role adapter used by Core composition.
func (m *CheckoutManager) Materializer() replica.Provider {
	return ResticManifestMaterializer{CheckoutManager: m}
}

// ProvideRole lets a trusted assembly register the adapter after the selected
// snapshot provider and checkout manager are available.
func (m *CheckoutManager) ProvideRole(h host.Host) error {
	if h == nil {
		return errs.New(errs.InvalidInput, "replica_host_required", "Replica provider 注册需要宿主")
	}
	return h.ProvideRole(replica.Role, m.Materializer())
}

// Cleanup 删除已释放且无活动引用的本地副本。它是内部清理钩子，不是公共
// workspace 操作；任何 unknown、活动租约或未处理候选都会阻止删除。
func (m *CheckoutManager) Cleanup(ctx context.Context, in replica.CleanupInput) error {
	r, privatePath, err := m.replicaRow(ctx, in.ReplicaID, in.Owner)
	if err != nil {
		return err
	}
	if r.state == "unknown" || r.state == "materializing" || r.state == "materialized" || r.state == "capturing" || r.state == "retained" {
		return errs.New(errs.Conflict, "replica_cleanup_blocked", "活动或未知状态的 Replica 禁止清理")
	}
	if r.leaseID != "" && r.leaseExpiry > time.Now().UTC().UnixMilli() {
		return errs.New(errs.Conflict, "replica_lease_active", "活动 Replica lease 禁止清理")
	}
	if !checkoutPathOrMissingSecure(privatePath, m.root, in.ReplicaID) {
		return errs.New(errs.PermissionDenied, "replica_path_untrusted", "Replica 路径边界已改变")
	}
	artifactDir := filepath.Join(m.root, "artifacts", in.ReplicaID)
	if !artifactRootSecure(m.root) || !artifactDirSecure(artifactDir, m.root, in.ReplicaID) {
		return errs.New(errs.PermissionDenied, "replica_artifact_path_untrusted", "Replica 改动引用目录边界已改变")
	}
	return m.store.Tx(ctx, func(tx host.Tx) error {
		var activeLease int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM p_filesystem_replica_lease WHERE replica=? AND released_at IS NULL AND expires_at>?`, in.ReplicaID, time.Now().UTC().UnixMilli()).Scan(&activeLease); err != nil {
			return errs.Wrap(err, errs.Unavailable, "replica_lease_check_failed", "无法检查 Replica lease")
		}
		if activeLease != 0 {
			return errs.New(errs.Conflict, "replica_lease_active", "活动 Replica lease 禁止清理")
		}
		// A released Replica has already passed the owner/lease CAS and cannot
		// be written by the still-running start Work. Allow its directory to be
		// removed before that Work's terminal row is persisted; otherwise a
		// failed PrepareThread would have no later finalizer to run Cleanup.
		if r.workRef != "" && r.state != "released" {
			var workState string
			err := tx.QueryRowContext(ctx, `SELECT state FROM work WHERE id=?`, r.workRef).Scan(&workState)
			if errors.Is(err, sql.ErrNoRows) {
				return errs.New(errs.Conflict, "replica_work_unknown", "Replica 绑定的 Work 不存在，禁止清理")
			}
			if err != nil {
				return errs.Wrap(err, errs.Unavailable, "replica_work_check_failed", "无法检查 Replica 绑定的 Work")
			}
			if workState != "succeeded" && workState != "failed" && workState != "cancelled" {
				return errs.New(errs.Conflict, "replica_work_active", "活动 Work 引用的 Replica 禁止清理")
			}
		}
		if r.candidateRef != "" {
			return errs.New(errs.Conflict, "replica_candidate_active", "仍有候选引用的 Replica 禁止清理")
		}
		if err := ensureNoCandidateReference(ctx, tx, in.ReplicaID); err != nil {
			return err
		}
		coreReady, err := coreReplicaSchema(ctx, tx)
		if err != nil {
			return err
		}
		if coreReady {
			var coreActiveLease int
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM res_replica_lease WHERE replica=? AND released_at IS NULL AND expires_at>?`, in.ReplicaID, time.Now().UTC().UnixMilli()).Scan(&coreActiveLease); err != nil {
				return errs.Wrap(err, errs.Unavailable, "replica_core_lease_check_failed", "无法检查 Core Replica lease")
			}
			if coreActiveLease != 0 {
				return errs.New(errs.Conflict, "replica_lease_active", "活动 Core Replica lease 禁止清理")
			}
			var coreVersion int64
			if err := tx.QueryRowContext(ctx, `SELECT version FROM res_replica WHERE id=? AND owner=? AND state='released' AND released_at IS NOT NULL`, in.ReplicaID, in.Owner).Scan(&coreVersion); err != nil {
				return errs.Wrap(err, errs.Unavailable, "replica_core_unavailable", "无法读取 Core Replica 清理版本")
			}
			result, err := tx.ExecContext(ctx, `UPDATE res_replica SET version=version+1 WHERE id=? AND owner=? AND state='released' AND released_at IS NOT NULL AND version=?`, in.ReplicaID, in.Owner, coreVersion)
			if err != nil {
				return err
			}
			if rows, rowsErr := result.RowsAffected(); rowsErr != nil || rows != 1 {
				if rowsErr != nil {
					return rowsErr
				}
				return errs.New(errs.Conflict, "replica_cleanup_raced", "Core Replica 清理状态已改变")
			}
		}
		result, err := tx.ExecContext(ctx, `UPDATE p_filesystem_replica SET version=version+1 WHERE id=? AND owner=? AND state='released' AND released_at IS NOT NULL AND version=?`, in.ReplicaID, in.Owner, r.version)
		if err != nil {
			return err
		}
		if rows, rowsErr := result.RowsAffected(); rowsErr != nil || rows != 1 {
			if rowsErr != nil {
				return rowsErr
			}
			return errs.New(errs.Conflict, "replica_cleanup_raced", "Replica 清理状态已改变")
		}
		if !checkoutPathOrMissingSecure(privatePath, m.root, in.ReplicaID) || !artifactRootSecure(m.root) || !artifactDirSecure(artifactDir, m.root, in.ReplicaID) {
			return errs.New(errs.PermissionDenied, "replica_path_untrusted", "Replica 清理路径边界已改变")
		}
		if err := removeNoFollowTree(m.root, in.ReplicaID); err != nil {
			return errs.Wrap(err, errs.Unavailable, "replica_cleanup_failed", "无法清理 Replica 副本")
		}
		if err := removeNoFollowTree(m.root, filepath.Join("artifacts", in.ReplicaID)); err != nil {
			return errs.Wrap(err, errs.Unavailable, "replica_cleanup_failed", "无法清理 Replica 改动引用")
		}
		now := time.Now().UTC().UnixMilli()
		if _, err := tx.ExecContext(ctx, `UPDATE p_filesystem_replica_artifact SET released_at=coalesce(released_at,?) WHERE replica=?`, now, in.ReplicaID); err != nil {
			return err
		}
		if coreReady {
			if _, err := tx.ExecContext(ctx, `UPDATE res_replica_artifact SET released_at=coalesce(released_at,?) WHERE replica=?`, now, in.ReplicaID); err != nil {
				return err
			}
		}
		return nil
	})
}

// RenewLease extends the provider-private Replica lease while the owner is
// still active. Lease loss is a conflict and never silently recreates a lease.
func (m *CheckoutManager) RenewLease(ctx context.Context, replicaID, owner string, ttl time.Duration) (time.Time, error) {
	if ttl < time.Second || ttl > 24*time.Hour {
		return time.Time{}, errs.New(errs.InvalidInput, "replica_lease_ttl_invalid", "Replica lease 时长必须在 1 秒到 24 小时之间")
	}
	r, _, err := m.replicaRow(ctx, replicaID, owner)
	if err != nil {
		return time.Time{}, err
	}
	if r.leaseID == "" || r.state == "released" || r.state == "retained" || r.state == "unknown" {
		return time.Time{}, errs.New(errs.Conflict, "replica_lease_lost", "Replica lease 不存在或已失效")
	}
	now := time.Now().UTC()
	expires := now.Add(ttl)
	if r.leaseExpiry <= now.UnixMilli() {
		return time.Time{}, errs.New(errs.Conflict, "replica_lease_lost", "Replica lease 已过期")
	}
	if err := m.store.Tx(ctx, func(tx host.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE p_filesystem_replica_lease SET expires_at=?,renewed_at=? WHERE id=? AND owner=? AND released_at IS NULL AND expires_at>?`, expires.UnixMilli(), now.UnixMilli(), r.leaseID, owner, now.UnixMilli())
		if err != nil {
			return err
		}
		if rows, rowsErr := result.RowsAffected(); rowsErr != nil || rows != 1 {
			if rowsErr != nil {
				return rowsErr
			}
			return errs.New(errs.Conflict, "replica_lease_lost", "Replica lease 已被释放或过期")
		}
		result, err = tx.ExecContext(ctx, `UPDATE p_filesystem_replica SET lease_expires_at=?,version=version+1 WHERE id=? AND owner=? AND released_at IS NULL`, expires.UnixMilli(), replicaID, owner)
		if err != nil {
			return err
		}
		if rows, rowsErr := result.RowsAffected(); rowsErr != nil || rows != 1 {
			if rowsErr != nil {
				return rowsErr
			}
			return errs.New(errs.Conflict, "replica_state_changed", "Replica 状态在续租期间已改变")
		}
		return syncCoreRenew(ctx, tx, replicaID, owner, r.leaseID, expires, now)
	}); err != nil {
		return time.Time{}, err
	}
	return expires, nil
}

func (m *CheckoutManager) Capabilities() []host.Capability {
	ready := false
	if (runtime.GOOS == "darwin" || runtime.GOOS == "linux") && m.snapshots != nil && m.snapshots.Location() != "" {
		if replicaRootSecure(m.root) {
			ready = true
		}
	}
	capability := host.Capability{Name: materializerRole, Ready: ready}
	if !ready {
		capability.Reason = "受控 Replica 根或 snapshot provider 不可用"
	}
	return []host.Capability{capability}
}

var _ replica.Materializer = ResticManifestMaterializer{}
var _ replica.Provider = ResticManifestMaterializer{}
var _ replica.DeltaCollector = ResticManifestMaterializer{}

type replicaRowData struct {
	id, workspace, baselineID, owner, provider, materializer, mode, state, pathRef, path, baselineManifestRef, manifestRef, deltaRef, candidateRef, workRef, leaseID string
	leaseExpiry, version                                                                                                                                             int64
	verifiedRevision                                                                                                                                                 string
}

func (m *CheckoutManager) replicaRow(ctx context.Context, id, owner string) (replicaRowData, string, error) {
	if !validOpaqueID(id, "rep_") {
		return replicaRowData{}, "", errs.New(errs.InvalidInput, "replica_id_invalid", "Replica ID 必须为 rep_ 加 ULID")
	}
	if !validOwner(owner) {
		return replicaRowData{}, "", errs.New(errs.InvalidInput, "replica_owner_invalid", "Replica owner 无效")
	}
	var r replicaRowData
	err := m.store.DB().QueryRowContext(ctx, `SELECT id,workspace,baseline_id,owner,provider,materializer,mode,state,path_ref,path,coalesce(baseline_manifest_ref,''),coalesce(manifest_ref,''),coalesce(delta_ref,''),coalesce(candidate_ref,''),coalesce(work_ref,''),coalesce(lease_id,''),coalesce(lease_expires_at,0),version,coalesce(verified_source_revision,'') FROM p_filesystem_replica WHERE id=?`, id).Scan(&r.id, &r.workspace, &r.baselineID, &r.owner, &r.provider, &r.materializer, &r.mode, &r.state, &r.pathRef, &r.path, &r.baselineManifestRef, &r.manifestRef, &r.deltaRef, &r.candidateRef, &r.workRef, &r.leaseID, &r.leaseExpiry, &r.version, &r.verifiedRevision)
	if errors.Is(err, sql.ErrNoRows) {
		return replicaRowData{}, "", errs.New(errs.NotFound, "replica_not_found", "Replica 不存在")
	}
	if err != nil {
		return replicaRowData{}, "", errs.Wrap(err, errs.Unavailable, "replica_unavailable", "无法读取 Replica 登记")
	}
	if r.owner != owner {
		return replicaRowData{}, "", errs.New(errs.PermissionDenied, "replica_owner_required", "只有 Replica owner 能操作")
	}
	if r.provider != materializerProvider || r.materializer != materializerRole || r.mode != materializerMode {
		return replicaRowData{}, "", errs.New(errs.Conflict, "replica_provider_mismatch", "Replica provider 或物化模式与当前入口不一致")
	}
	if r.pathRef != id || !checkoutPathOrMissingSecure(r.path, m.root, id) {
		return replicaRowData{}, "", errs.New(errs.PermissionDenied, "replica_path_untrusted", "Replica 受控路径边界已改变")
	}
	return r, r.path, nil
}

func (m *CheckoutManager) verifiedReplicaRevision(ctx context.Context, row replicaRowData) (string, error) {
	var source, revision string
	if err := m.store.DB().QueryRowContext(ctx, `SELECT source_ref,revision FROM p_filesystem_replica_baseline WHERE id=? AND workspace=?`, row.baselineID, row.workspace).Scan(&source, &revision); err != nil {
		return "", errs.Wrap(err, errs.Unavailable, "replica_baseline_unavailable", "无法读取 Replica 基线 revision")
	}
	if row.verifiedRevision == "" || row.verifiedRevision != revision || row.baselineManifestRef == "" {
		return "", errs.New(errs.Conflict, "replica_snapshot_unverified", "Replica 缺少固定快照恢复核验，请准备新副本")
	}
	return revision, m.requireSnapshotRevision(ctx, row.workspace, source, revision)
}

func (m *CheckoutManager) baselineEntries(ctx context.Context, baselineID string) ([]replica.ManifestEntry, error) {
	var raw string
	if err := m.store.DB().QueryRowContext(ctx, `SELECT manifest FROM p_filesystem_replica_baseline WHERE id=?`, baselineID).Scan(&raw); err != nil {
		return nil, errs.Wrap(err, errs.Unavailable, "replica_baseline_unavailable", "无法读取 Replica 基线清单")
	}
	var entries []replica.ManifestEntry
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		return nil, errs.Wrap(err, errs.Unavailable, "replica_manifest_invalid", "Replica 基线清单不可解析")
	}
	return entries, nil
}

func (m *CheckoutManager) replicaBaselineEntries(ctx context.Context, row replicaRowData) ([]replica.ManifestEntry, error) {
	if row.baselineManifestRef != "" {
		return m.manifestEntries(ctx, row.baselineManifestRef)
	}
	return m.baselineEntries(ctx, row.baselineID)
}

func (m *CheckoutManager) manifestEntries(ctx context.Context, ref string) ([]replica.ManifestEntry, error) {
	var raw string
	if err := m.store.DB().QueryRowContext(ctx, `SELECT entries FROM p_filesystem_replica_manifest WHERE ref=?`, ref).Scan(&raw); err != nil {
		return nil, err
	}
	var entries []replica.ManifestEntry
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		return nil, err
	}
	return entries, nil
}

func (m *CheckoutManager) replicaExcludes(ctx context.Context, baselineID string, includeDefaults bool) ([]string, error) {
	var raw string
	if err := m.store.DB().QueryRowContext(ctx, `SELECT excludes FROM p_filesystem_replica_baseline WHERE id=?`, baselineID).Scan(&raw); err != nil {
		return nil, errs.Wrap(err, errs.Unavailable, "replica_baseline_unavailable", "无法读取 Replica 排除规则")
	}
	return decodeExcludes(raw, includeDefaults)
}

func (m *CheckoutManager) copyReplicaArtifact(ctx context.Context, replicaID, privatePath, rel string, size int64, digest string) (replica.ArtifactRef, error) {
	if err := validateRelativePath(rel); err != nil {
		return replica.ArtifactRef{}, err
	}
	ref := newOpaqueID("art_")
	dir := filepath.Join(m.root, "artifacts", replicaID)
	if !validOpaqueID(replicaID, "rep_") {
		return replica.ArtifactRef{}, errs.New(errs.InvalidInput, "replica_id_invalid", "Replica ID 无效")
	}
	if err := ensureArtifactDir(dir, m.root, replicaID); err != nil {
		return replica.ArtifactRef{}, errs.Wrap(err, errs.PermissionDenied, "replica_artifact_path_untrusted", "改动引用目录边界已改变")
	}
	if !artifactRootSecure(m.root) {
		return replica.ArtifactRef{}, errs.New(errs.PermissionDenied, "replica_artifact_path_untrusted", "改动引用根目录边界已改变")
	}
	dst := filepath.Join(dir, ref)
	if !artifactPathSecure(dst, m.root, replicaID, ref) {
		return replica.ArtifactRef{}, errs.New(errs.PermissionDenied, "replica_artifact_path_untrusted", "改动引用目录越出受控根")
	}
	src := filepath.Join(privatePath, filepath.FromSlash(rel))
	before, err := os.Lstat(src)
	if err != nil || before.Mode()&os.ModeSymlink != 0 || !before.Mode().IsRegular() {
		return replica.ArtifactRef{}, errs.New(errs.Conflict, "replica_file_changed", "改动文件在复制前已被替换")
	}
	in, err := openNoFollowPath(privatePath, rel, os.O_RDONLY, 0)
	if err != nil {
		return replica.ArtifactRef{}, errs.Wrap(err, errs.Unavailable, "replica_artifact_unavailable", "无法读取改动文件")
	}
	out, err := openNoFollowPath(m.root, filepath.Join("artifacts", replicaID, ref), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		_ = in.Close()
		return replica.ArtifactRef{}, errs.Wrap(err, errs.Unavailable, "replica_artifact_unavailable", "无法创建改动引用")
	}
	opened, statErr := in.Stat()
	if statErr != nil || !opened.Mode().IsRegular() || opened.Size() != before.Size() {
		_ = in.Close()
		_ = out.Close()
		_ = removeNoFollowPath(m.root, filepath.Join("artifacts", replicaID, ref))
		return replica.ArtifactRef{}, errs.New(errs.Conflict, "replica_file_changed", "改动文件在打开时已被替换")
	}
	hash := sha256.New()
	_, copyErr := io.Copy(io.MultiWriter(out, hash), in)
	closeErr := errors.Join(in.Close(), out.Close())
	if copyErr != nil || closeErr != nil {
		_ = removeNoFollowPath(m.root, filepath.Join("artifacts", replicaID, ref))
		return replica.ArtifactRef{}, errs.Wrap(errors.Join(copyErr, closeErr), errs.Unavailable, "replica_artifact_unavailable", "无法保存改动引用")
	}
	if digest != "" && digest != "sha256:"+hex.EncodeToString(hash.Sum(nil)) {
		_ = removeNoFollowPath(m.root, filepath.Join("artifacts", replicaID, ref))
		return replica.ArtifactRef{}, errs.New(errs.Conflict, "replica_file_changed", "改动文件在复制期间已变化")
	}
	after, statErr := os.Lstat(src)
	if statErr != nil || after.Mode()&os.ModeSymlink != 0 || !after.Mode().IsRegular() || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
		_ = removeNoFollowPath(m.root, filepath.Join("artifacts", replicaID, ref))
		return replica.ArtifactRef{}, errs.New(errs.Conflict, "replica_file_changed", "改动文件在复制后已被替换")
	}
	if err := m.store.Tx(ctx, func(tx host.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO p_filesystem_replica_artifact(ref,replica,kind,path,size,digest,created_at) VALUES(?,?,?,?,?,?,?)`, ref, replicaID, "file", dst, size, digest, time.Now().UTC().UnixMilli())
		return err
	}); err != nil {
		_ = removeNoFollowPath(m.root, filepath.Join("artifacts", replicaID, ref))
		return replica.ArtifactRef{}, errs.Wrap(err, errs.Unavailable, "replica_artifact_unavailable", "无法登记改动引用")
	}
	return replica.ArtifactRef{Ref: ref, Kind: "file", Size: size, Digest: digest}, nil
}

// verifyCoreMaterialized keeps the idempotent Materialize retry on the Core
// authority. The provider-private row alone is not enough to hand a caller a
// usable receipt when a previous transaction only committed half its mirror.
func (m *CheckoutManager) verifyCoreMaterialized(ctx context.Context, replicaID, owner, baselineID, leaseID string) error {
	ready, err := coreReplicaSchema(ctx, m.store.DB())
	if err != nil || !ready {
		return err
	}
	var coreOwner, coreBaseline, coreProvider, coreMaterializer, coreMode, coreState string
	if err := m.store.DB().QueryRowContext(ctx, `SELECT owner,baseline_id,provider,materializer,mode,state FROM res_replica WHERE id=?`, replicaID).Scan(&coreOwner, &coreBaseline, &coreProvider, &coreMaterializer, &coreMode, &coreState); errors.Is(err, sql.ErrNoRows) {
		return errs.New(errs.UnknownOutcome, "replica_core_state_unknown", "Replica 私有记录存在，但 Core 登记缺失")
	} else if err != nil {
		return errs.Wrap(err, errs.Unavailable, "replica_core_state_unavailable", "无法核对 Core Replica 状态")
	}
	if coreOwner != owner || coreBaseline != baselineID || coreProvider != materializerProvider || coreMaterializer != materializerRole || coreMode != materializerMode || coreState != "materialized" {
		return errs.New(errs.UnknownOutcome, "replica_core_state_unknown", "Replica 私有状态与 Core 权威状态不一致")
	}
	var activeLease int
	if err := m.store.DB().QueryRowContext(ctx, `SELECT count(*) FROM res_replica_lease WHERE id=? AND replica=? AND owner=? AND released_at IS NULL AND expires_at>?`, leaseID, replicaID, owner, time.Now().UTC().UnixMilli()).Scan(&activeLease); err != nil {
		return errs.Wrap(err, errs.Unavailable, "replica_core_lease_unavailable", "无法核对 Core Replica lease")
	}
	if activeLease != 1 {
		return errs.New(errs.UnknownOutcome, "replica_core_lease_unknown", "Replica 私有 lease 与 Core 权威 lease 不一致")
	}
	var coreLease string
	if err := m.store.DB().QueryRowContext(ctx, `SELECT id FROM res_replica_lease WHERE replica=? AND released_at IS NULL ORDER BY expires_at DESC LIMIT 1`, replicaID).Scan(&coreLease); err != nil {
		return errs.Wrap(err, errs.UnknownOutcome, "replica_core_lease_unknown", "无法读取 Core Replica lease")
	}
	if coreLease != leaseID {
		return errs.New(errs.UnknownOutcome, "replica_core_lease_unknown", "Replica 私有 lease 与 Core 权威 lease ID 不一致")
	}
	return nil
}

func (m *CheckoutManager) markReplicaUnknown(ctx context.Context, id string) error {
	return m.store.Tx(ctx, func(tx host.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE p_filesystem_replica SET state='unknown',version=version+1 WHERE id=? AND released_at IS NULL`, id); err != nil {
			return err
		}
		return syncCoreUnknown(ctx, tx, id)
	})
}

func ensureNoCandidateReference(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, replicaID string) error {
	var exists int
	err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name='res_candidate'`).Scan(&exists)
	if err != nil {
		return errs.Wrap(err, errs.Unavailable, "replica_candidate_check_failed", "无法检查候选表")
	}
	if exists == 0 {
		return nil
	}
	var count int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM res_candidate WHERE replica_id=? AND state IN ('submitted','checking','clean','conflict')`, replicaID).Scan(&count); err != nil {
		return errs.Wrap(err, errs.Unavailable, "replica_candidate_check_failed", "无法检查候选引用")
	}
	if count != 0 {
		return errs.New(errs.Conflict, "replica_candidate_active", "仍有未处理候选引用 Replica")
	}
	return nil
}

func validateProbeInput(in replica.ProbeInput) error {
	if !validWorkspaceID(in.Workspace) || !validOwner(in.Owner) || !validSourceRef(in.Source) || !validRevision(in.Revision) {
		return errs.New(errs.InvalidInput, "replica_probe_invalid", "Replica 探测需要工作区、逻辑源、revision 与 owner")
	}
	return nil
}

func validateBaselineInput(in replica.BaselineInput) error {
	if !validWorkspaceID(in.Workspace) || !validOwner(in.Owner) || !validSourceRef(in.Source) || !validRevision(in.Revision) {
		return errs.New(errs.InvalidInput, "replica_baseline_invalid", "Replica 基线需要工作区、逻辑源、revision 与 owner")
	}
	return nil
}

func validateMaterializeInput(in replica.MaterializeInput) error {
	if !validOpaqueID(in.BaselineID, "base_") || !validOpaqueID(in.ReplicaID, "rep_") || !validOwner(in.Owner) {
		return errs.New(errs.InvalidInput, "replica_materialize_invalid", "Replica 物化引用或 owner 无效")
	}
	if in.CheckoutID != "" && !validOpaqueID(in.CheckoutID, "co_") {
		return errs.New(errs.InvalidInput, "checkout_id_invalid", "绑定的 checkout ID 无效")
	}
	return nil
}

func validateCaptureInput(in replica.CaptureDeltaInput) error {
	if !validOpaqueID(in.ReplicaID, "rep_") || !validOpaqueID(in.BaselineID, "base_") || !validOwner(in.Owner) {
		return errs.New(errs.InvalidInput, "replica_capture_invalid", "Replica 改动集引用或 owner 无效")
	}
	return nil
}

func resolveReplicaWorkRef(persisted, requested string, work host.WorkHandle) (string, error) {
	if work != nil {
		derived := string(work.ID())
		if requested != "" && requested != derived {
			return "", errs.New(errs.Conflict, "replica_work_mismatch", "Replica WorkRef 与 Work ID 不一致")
		}
		requested = derived
	}
	if requested != "" && !validWorkRef(requested) {
		return "", errs.New(errs.InvalidInput, "replica_work_invalid", "Replica WorkRef 无效")
	}
	if persisted != "" && requested != "" && persisted != requested {
		return "", errs.New(errs.Conflict, "replica_work_mismatch", "Replica WorkRef 与登记不一致")
	}
	if persisted == "" && requested != "" {
		return "", errs.New(errs.Precondition, "replica_work_unbound", "Replica 尚未绑定该 Work，拒绝追加未登记的 Work 引用")
	}
	return persistedOrRequested(persisted, requested), nil
}

func persistedOrRequested(persisted, requested string) string {
	if persisted != "" {
		return persisted
	}
	return requested
}

func validateReleaseInput(in replica.ReleaseInput) error {
	if !validOpaqueID(in.ReplicaID, "rep_") || !validOwner(in.Owner) {
		return errs.New(errs.InvalidInput, "replica_release_invalid", "Replica 释放引用或 owner 无效")
	}
	switch in.Disposition {
	case "capture_delta", "discard", "retain":
	default:
		return errs.New(errs.InvalidInput, "replica_disposition_invalid", "释放必须指定 capture_delta、discard 或 retain")
	}
	if in.ExpectedBaseline != "" && !validOpaqueID(in.ExpectedBaseline, "base_") {
		return errs.New(errs.InvalidInput, "replica_baseline_invalid", "预期基线引用无效")
	}
	return nil
}

func validOpaqueID(value, prefix string) bool {
	return strings.HasPrefix(value, prefix) && ulidValue(strings.TrimPrefix(value, prefix))
}

func ulidValue(value string) bool {
	_, err := ulid.ParseStrict(value)
	return err == nil
}

func validOpaqueString(value string) bool {
	return value != "" && len(value) <= 1024 && !filepath.IsAbs(value) && !strings.ContainsAny(value, "\\\x00\r\n") && !strings.Contains(value, "../") && !strings.Contains(value, "/../")
}

func validOwner(value string) bool {
	return validOpaqueString(value) && !strings.ContainsAny(value, ":/")
}

func validSourceRef(value string) bool {
	kind, _, err := ids.Parse(value)
	return err == nil && kind == ids.KindSnapshot && !strings.Contains(value, ":")
}

func validRevision(value string) bool {
	return validOpaqueString(value) && !strings.Contains(value, "/")
}

func validWorkRef(value string) bool {
	return validOpaqueString(value) && !strings.ContainsAny(value, ":/")
}

func validWorkspaceID(value string) bool {
	kind, _, err := ids.Parse(value)
	return err == nil && kind == ids.KindWorkspace
}

func newOpaqueID(prefix string) string { return prefix + ulid.Make().String() }

func checkoutPathForID(candidate, root, id string) bool {
	if strings.HasPrefix(id, "rep_") || strings.HasPrefix(id, "co_") {
		return checkoutPathSecure(candidate, root, id)
	}
	return id == "artifacts" && filepath.Clean(candidate) == filepath.Join(filepath.Clean(root), "artifacts")
}

func checkoutPathOrMissingSecure(candidate, root, id string) bool {
	if _, err := os.Lstat(candidate); errors.Is(err, os.ErrNotExist) {
		return replicaRootSecure(root) && validOpaqueID(id, "rep_") && filepath.Clean(candidate) == filepath.Join(filepath.Clean(root), id)
	}
	return checkoutPathForID(candidate, root, id)
}

func newReplicaPathSecure(candidate, root, id string) bool {
	if !strings.HasPrefix(id, "rep_") || !validOpaqueID(id, "rep_") {
		return false
	}
	rootInfo, err := os.Lstat(root)
	if err != nil || !rootInfo.IsDir() || rootInfo.Mode()&os.ModeSymlink != 0 || rootInfo.Mode().Perm()&0077 != 0 {
		return false
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil || filepath.Clean(realRoot) != filepath.Clean(root) {
		return false
	}
	return filepath.Clean(candidate) == filepath.Join(filepath.Clean(root), id)
}

func replicaRootSecure(root string) bool {
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0077 != 0 {
		return false
	}
	canonical, err := filepath.EvalSymlinks(root)
	return err == nil && filepath.Clean(canonical) == filepath.Clean(root)
}

func artifactPathSecure(candidate, root, replicaID, ref string) bool {
	if !validOpaqueID(replicaID, "rep_") || !validOpaqueID(ref, "art_") {
		return false
	}
	expected := filepath.Join(filepath.Clean(root), "artifacts", replicaID, ref)
	return filepath.Clean(candidate) == expected
}

func artifactDirSecure(candidate, root, replicaID string) bool {
	if !validOpaqueID(replicaID, "rep_") {
		return false
	}
	expected := filepath.Join(filepath.Clean(root), "artifacts", replicaID)
	if filepath.Clean(candidate) != expected {
		return false
	}
	info, err := os.Lstat(candidate)
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0077 != 0 {
		return false
	}
	canonical, err := filepath.EvalSymlinks(candidate)
	return err == nil && filepath.Clean(canonical) == expected
}

func artifactRootSecure(root string) bool {
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0077 != 0 {
		return false
	}
	canonicalRoot, err := filepath.EvalSymlinks(root)
	if err != nil || filepath.Clean(canonicalRoot) != filepath.Clean(root) {
		return false
	}
	artifacts := filepath.Join(root, "artifacts")
	if info, err := os.Lstat(artifacts); err == nil {
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0077 != 0 {
			return false
		}
		canonical, evalErr := filepath.EvalSymlinks(artifacts)
		return evalErr == nil && filepath.Clean(canonical) == filepath.Clean(artifacts)
	} else if !errors.Is(err, os.ErrNotExist) {
		return false
	}
	return true
}

func ensureArtifactDir(dir, root, replicaID string) error {
	if !artifactRootSecure(root) || !validOpaqueID(replicaID, "rep_") || !artifactDirSecure(dir, root, replicaID) {
		return errors.New("artifact directory boundary is not trusted")
	}
	if err := mkdirNoFollowDir(root, filepath.Join("artifacts", replicaID), 0700); err != nil {
		return err
	}
	if !artifactRootSecure(root) || !artifactDirSecure(dir, root, replicaID) {
		return errors.New("artifact directory boundary changed")
	}
	return nil
}

func normalizeExcludes(values []string, includeDefaults bool) []string {
	seen := map[string]struct{}{}
	result := make([]string, 0, len(values)+len(defaultReplicaExcludes))
	if includeDefaults {
		values = append(append([]string(nil), defaultReplicaExcludes...), values...)
	}
	for _, value := range values {
		value = path.Clean(strings.TrimSpace(strings.ReplaceAll(value, "\\", "/")))
		if value == "." || value == ".." || strings.HasPrefix(value, "../") || strings.HasPrefix(value, "/") {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	sort.Strings(result)
	return result
}

func decodeExcludes(raw string, includeDefaults bool) ([]string, error) {
	var values []string
	if err := json.Unmarshal([]byte(raw), &values); err != nil {
		return nil, errs.Wrap(err, errs.Unavailable, "replica_manifest_invalid", "Replica 排除规则不可解析")
	}
	return normalizeExcludes(values, includeDefaults), nil
}

func validateRelativePath(value string) error {
	clean := path.Clean(strings.ReplaceAll(value, "\\", "/"))
	if value == "" || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") || clean != strings.ReplaceAll(value, "\\", "/") {
		return errs.New(errs.InvalidInput, "replica_path_invalid", "改动路径必须是 Workspace 相对路径")
	}
	return nil
}

func excludedReplicaPath(rel string, excludes []string) bool {
	for _, exclude := range excludes {
		if rel == exclude || strings.HasPrefix(rel, exclude+"/") {
			return true
		}
		if matched, _ := path.Match(exclude, rel); matched {
			return true
		}
	}
	return false
}

func scanReplica(root string, excludes []string) ([]replica.ManifestEntry, error) {
	entries := make([]replica.ManifestEntry, 0)
	err := filepath.WalkDir(root, func(current string, dirent fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if current == root {
			return nil
		}
		rel, err := filepath.Rel(root, current)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if excludedReplicaPath(rel, excludes) {
			if dirent.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := dirent.Info()
		if err != nil {
			return err
		}
		entry := replica.ManifestEntry{Path: rel, Size: info.Size(), ModTime: info.ModTime().UTC(), Mode: uint32(info.Mode().Perm())}
		switch {
		case dirent.Type()&os.ModeSymlink != 0:
			entry.Kind = "symlink"
			entry.Size = 0
			target, targetErr := os.Readlink(current)
			if targetErr != nil {
				return targetErr
			}
			entry.Link = safeLinkTarget(target)
		case info.IsDir():
			entry.Kind = "directory"
		case info.Mode().IsRegular():
			entry.Kind = "file"
			digest, digestErr := digestFile(root, rel)
			if digestErr != nil {
				return digestErr
			}
			entry.Digest = digest
		default:
			return fmt.Errorf("unsupported filesystem entry %q", rel)
		}
		entries = append(entries, entry)
		return nil
	})
	if err != nil {
		return nil, errs.Wrap(err, errs.Unavailable, "replica_manifest_unavailable", "无法读取 Replica 清单")
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	return entries, nil
}

func digestFile(root, relative string) (string, error) {
	file, err := openNoFollowPath(root, relative, os.O_RDONLY, 0)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(hash.Sum(nil)), nil
}

func manifestEqual(left, right []replica.ManifestEntry) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i].Path != right[i].Path || left[i].Kind != right[i].Kind || left[i].Size != right[i].Size || left[i].ModTime != right[i].ModTime || left[i].Digest != right[i].Digest || left[i].Mode != right[i].Mode || left[i].Link != right[i].Link {
			return false
		}
	}
	return true
}

func diffManifest(baseEntries, current []replica.ManifestEntry) ([]replica.Change, []string) {
	baseByPath := make(map[string]replica.ManifestEntry, len(baseEntries))
	for _, item := range baseEntries {
		baseByPath[item.Path] = item
	}
	curByPath := make(map[string]replica.ManifestEntry, len(current))
	for _, item := range current {
		curByPath[item.Path] = item
	}
	changed := make([]replica.Change, 0)
	for _, item := range current {
		base, ok := baseByPath[item.Path]
		if ok && base.Kind == item.Kind && base.Size == item.Size && base.ModTime.Equal(item.ModTime) && base.Digest == item.Digest && base.Mode == item.Mode && base.Link == item.Link {
			continue
		}
		change := replica.Change{Path: item.Path, Kind: item.Kind, Size: item.Size, ModTime: item.ModTime, Mode: item.Mode, Link: item.Link, Digest: item.Digest}
		if ok {
			change.BaseRef = base.Digest
		}
		changed = append(changed, change)
	}
	deleted := make([]string, 0)
	for _, item := range baseEntries {
		if _, ok := curByPath[item.Path]; !ok {
			deleted = append(deleted, item.Path)
		}
	}
	sort.Slice(changed, func(i, j int) bool { return changed[i].Path < changed[j].Path })
	sort.Strings(deleted)
	return changed, deleted
}

func safeLinkTarget(target string) string {
	if target == "" || strings.ContainsAny(target, "\x00\r\n\\") || filepath.IsAbs(target) {
		return "opaque:" + digestString(target)
	}
	clean := path.Clean(strings.ReplaceAll(target, "\\", "/"))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.Contains(clean, ":") {
		return "opaque:" + digestString(target)
	}
	return clean
}

func digestString(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:])
}

func nullIfEmpty(value string) any {
	if value == "" {
		return nil
	}
	return value
}

// replicaWork lets the role call the existing snapshot Store contract while
// the Core operation owns the durable parent Work. It records no path or
// secret, and is intentionally local to this adapter.
type replicaWork struct{}

func (*replicaWork) ID() base.WorkID              { return "w_replica_materializer" }
func (*replicaWork) Stage(string, *base.Progress) {}
func (*replicaWork) Intent(string, any) (base.AttemptID, error) {
	return "att_replica_materializer", nil
}
func (*replicaWork) Outcome(base.AttemptID, any, error) error { return nil }
func (*replicaWork) Cancelled() <-chan struct{}               { return nil }

var _ host.WorkHandle = (*replicaWork)(nil)
