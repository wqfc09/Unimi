package files

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/roles/replica"
)

type replicaSQLTx interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

var coreReplicaTables = []string{"res_replica_baseline", "res_replica", "res_replica_lease", "res_replica_artifact"}

// coreReplicaSchema returns whether the Core authoritative replica facts are
// available. A partially migrated database is an error, never a reason to
// silently fall back to provider-private facts.
func coreReplicaSchema(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (bool, error) {
	var count int
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('res_replica_baseline','res_replica','res_replica_lease','res_replica_artifact')`).Scan(&count); err != nil {
		return false, errs.Wrap(err, errs.Unavailable, "replica_core_schema_unavailable", "无法检查 Core Replica 登记表")
	}
	if count == 0 {
		return false, nil
	}
	if count != len(coreReplicaTables) {
		return false, errs.New(errs.Unavailable, "replica_core_schema_incomplete", "Core Replica 登记表迁移不完整")
	}
	return true, nil
}

func syncCoreBaseline(ctx context.Context, tx replicaSQLTx, in replica.BaselineInput, receipt replica.BaselineReceipt, excludes []string) error {
	ready, err := coreReplicaSchema(ctx, tx)
	if err != nil || !ready {
		return err
	}
	var existing struct {
		id, workspace, source, revision, manifest, excludes, owner string
		resourceVersion, capturedAt                                int64
	}
	err = tx.QueryRowContext(ctx, `SELECT id,workspace,source_ref,revision,manifest_ref,excludes,owner,resource_version,captured_at FROM res_replica_baseline WHERE workspace=? AND source_ref=? AND revision=?`, in.Workspace, in.Source, in.Revision).
		Scan(&existing.id, &existing.workspace, &existing.source, &existing.revision, &existing.manifest, &existing.excludes, &existing.owner, &existing.resourceVersion, &existing.capturedAt)
	if err == nil {
		if existing.id != receipt.BaselineID || existing.workspace != in.Workspace || existing.source != in.Source || existing.revision != in.Revision || existing.manifest != receipt.ManifestRef || existing.excludes != encodeExcludes(excludes) || existing.owner != in.Owner || existing.resourceVersion != receipt.ResourceVersion {
			return errs.New(errs.Conflict, "replica_baseline_core_mismatch", "Core Replica 基线与 provider 基线登记不一致，请先对账")
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO res_replica_baseline(id,workspace,source_ref,revision,manifest_ref,excludes,owner,resource_version,captured_at) VALUES(?,?,?,?,?,?,?,?,?)`, receipt.BaselineID, in.Workspace, in.Source, in.Revision, receipt.ManifestRef, encodeExcludes(excludes), in.Owner, receipt.ResourceVersion, receipt.CapturedAt.UnixMilli()); err != nil {
		return err
	}
	return nil
}

func syncCoreMaterializing(ctx context.Context, tx replicaSQLTx, baseline struct {
	workspace, source, revision, manifestRef, owner, excludes string
}, in replica.MaterializeInput, leaseID string, now time.Time, workRef string) error {
	ready, err := coreReplicaSchema(ctx, tx)
	if err != nil || !ready {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO res_replica(id,workspace,owner,provider,materializer,baseline_id,baseline_ref,baseline_manifest_ref,mode,state,path_ref,manifest_ref,delta_ref,candidate_ref,work_ref,created_at,version) VALUES(?,?,?,?,?,?,?,?,?,'materializing',?,?,?,?,?,?,1)`, in.ReplicaID, baseline.workspace, in.Owner, materializerProvider, materializerRole, in.BaselineID, baseline.manifestRef, nil, materializerMode, in.ReplicaID, nil, nil, nil, nullIfEmpty(workRef), now.UnixMilli()); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO res_replica_lease(id,replica,owner,expires_at,renewed_at) VALUES(?,?,?,?,?)`, leaseID, in.ReplicaID, in.Owner, now.Add(replicaLeaseTTL).UnixMilli(), now.UnixMilli())
	return err
}

func syncCoreMaterialized(ctx context.Context, tx replicaSQLTx, replicaID, owner, baselineManifestRef, manifestRef, leaseID string, now, expires time.Time) error {
	ready, err := coreReplicaSchema(ctx, tx)
	if err != nil || !ready {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE res_replica SET state='materialized',baseline_manifest_ref=?,manifest_ref=?,materialized_at=?,version=version+1 WHERE id=? AND owner=? AND state='materializing' AND EXISTS (SELECT 1 FROM res_replica_lease WHERE id=? AND replica=? AND owner=? AND released_at IS NULL AND expires_at>?)`, baselineManifestRef, manifestRef, now.UnixMilli(), replicaID, owner, leaseID, replicaID, owner, now.UnixMilli())
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows != 1 {
		return errs.New(errs.Conflict, "replica_core_state_changed", "Core Replica 状态在物化期间已改变")
	}
	result, err = tx.ExecContext(ctx, `UPDATE res_replica_lease SET expires_at=?,renewed_at=? WHERE id=? AND replica=? AND owner=? AND released_at IS NULL AND expires_at>?`, expires.UnixMilli(), now.UnixMilli(), leaseID, replicaID, owner, now.UnixMilli())
	if err != nil {
		return err
	}
	if rows, rowsErr := result.RowsAffected(); rowsErr != nil || rows != 1 {
		if rowsErr != nil {
			return rowsErr
		}
		return errs.New(errs.Conflict, "replica_core_lease_changed", "Core Replica lease 在物化期间已改变")
	}
	return nil
}

func syncCoreUnknown(ctx context.Context, tx replicaSQLTx, replicaID string) error {
	ready, err := coreReplicaSchema(ctx, tx)
	if err != nil || !ready {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE res_replica SET state='unknown',version=version+1 WHERE id=? AND released_at IS NULL`, replicaID)
	if err != nil {
		return err
	}
	if rows, rowsErr := result.RowsAffected(); rowsErr != nil || rows != 1 {
		if rowsErr != nil {
			return rowsErr
		}
		return errs.New(errs.Conflict, "replica_core_state_changed", "Core Replica 结果状态已改变")
	}
	return nil
}

func syncCoreCapture(ctx context.Context, tx replicaSQLTx, replicaID, owner, leaseID, manifestRef, deltaRef string, changed []replica.Change, deltaSize int64) error {
	ready, err := coreReplicaSchema(ctx, tx)
	if err != nil || !ready {
		return err
	}
	now := time.Now().UTC().UnixMilli()
	for _, item := range changed {
		if item.Artifact == nil {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO res_replica_artifact(ref,replica,kind,size,digest,created_at) VALUES(?,?,?,?,?,?)`, item.Artifact.Ref, replicaID, item.Artifact.Kind, item.Artifact.Size, nullIfEmpty(item.Artifact.Digest), now); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO res_replica_artifact(ref,replica,kind,size,created_at) VALUES(?,?,?,?,?)`, deltaRef, replicaID, "change_set", deltaSize, now); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE res_replica SET state='materialized',manifest_ref=?,delta_ref=?,version=version+1 WHERE id=? AND owner=? AND state='capturing' AND EXISTS (SELECT 1 FROM res_replica_lease WHERE id=? AND replica=? AND owner=? AND released_at IS NULL AND expires_at>?)`, manifestRef, deltaRef, replicaID, owner, leaseID, replicaID, owner, now)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows != 1 {
		return errs.New(errs.Conflict, "replica_core_state_changed", "Core Replica 状态在捕获期间已改变")
	}
	return nil
}

func beginCoreCapture(ctx context.Context, tx replicaSQLTx, replicaID, owner, leaseID string) error {
	ready, err := coreReplicaSchema(ctx, tx)
	if err != nil || !ready {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE res_replica SET state='capturing',version=version+1 WHERE id=? AND owner=? AND state='materialized' AND EXISTS (SELECT 1 FROM res_replica_lease WHERE id=? AND replica=? AND owner=? AND released_at IS NULL AND expires_at>?)`, replicaID, owner, leaseID, replicaID, owner, time.Now().UTC().UnixMilli())
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows != 1 {
		return errs.New(errs.Conflict, "replica_core_state_changed", "Core Replica 已被其他捕获操作占用")
	}
	return nil
}

func endCoreCapture(ctx context.Context, tx replicaSQLTx, replicaID, owner, leaseID, manifestRef string) error {
	ready, err := coreReplicaSchema(ctx, tx)
	if err != nil || !ready {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE res_replica SET state='materialized',manifest_ref=?,version=version+1 WHERE id=? AND owner=? AND state='capturing' AND EXISTS (SELECT 1 FROM res_replica_lease WHERE id=? AND replica=? AND owner=? AND released_at IS NULL AND expires_at>?)`, manifestRef, replicaID, owner, leaseID, replicaID, owner, time.Now().UTC().UnixMilli())
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows != 1 {
		return errs.New(errs.Conflict, "replica_core_state_changed", "Core Replica 状态在捕获期间已改变")
	}
	return nil
}

func syncCoreRelease(ctx context.Context, tx replicaSQLTx, replicaID, owner, leaseID, state, deltaRef string, now time.Time) error {
	ready, err := coreReplicaSchema(ctx, tx)
	if err != nil || !ready {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE res_replica SET state=?,released_at=?,delta_ref=coalesce(?,delta_ref),version=version+1 WHERE id=? AND owner=? AND released_at IS NULL AND state='materialized' AND EXISTS (SELECT 1 FROM res_replica_lease WHERE id=? AND replica=? AND owner=? AND released_at IS NULL AND expires_at>?)`, state, now.UnixMilli(), nullIfEmpty(deltaRef), replicaID, owner, leaseID, replicaID, owner, now.UnixMilli())
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows != 1 {
		return errs.New(errs.Conflict, "replica_core_state_changed", "Core Replica 状态在释放期间已改变")
	}
	result, err = tx.ExecContext(ctx, `UPDATE res_replica_lease SET released_at=? WHERE id=? AND replica=? AND owner=? AND released_at IS NULL AND expires_at>?`, now.UnixMilli(), leaseID, replicaID, owner, now.UnixMilli())
	if err != nil {
		return err
	}
	if rows, rowsErr := result.RowsAffected(); rowsErr != nil || rows != 1 {
		if rowsErr != nil {
			return rowsErr
		}
		return errs.New(errs.Conflict, "replica_core_lease_changed", "Core Replica lease 状态已改变")
	}
	return nil
}

// syncCoreRetainedRelease completes the second half of a candidate lifecycle:
// the candidate has already captured its opaque ChangeSet and the provider's
// lease was released with disposition retain. Rejection may then discard the
// retained Replica without pretending an active lease still exists.
func syncCoreRetainedRelease(ctx context.Context, tx replicaSQLTx, replicaID, owner string, now time.Time) error {
	ready, err := coreReplicaSchema(ctx, tx)
	if err != nil || !ready {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE res_replica SET state='released',released_at=?,version=version+1 WHERE id=? AND owner=? AND state='retained' AND released_at IS NOT NULL`, now.UnixMilli(), replicaID, owner)
	if err != nil {
		return err
	}
	if rows, rowsErr := result.RowsAffected(); rowsErr != nil || rows != 1 {
		if rowsErr != nil {
			return rowsErr
		}
		return errs.New(errs.Conflict, "replica_core_state_changed", "Core Replica 保留状态已改变")
	}
	return nil
}

func syncCoreRenew(ctx context.Context, tx replicaSQLTx, replicaID, owner, leaseID string, expires, renewed time.Time) error {
	ready, err := coreReplicaSchema(ctx, tx)
	if err != nil || !ready {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE res_replica_lease SET expires_at=?,renewed_at=? WHERE id=? AND replica=? AND owner=? AND released_at IS NULL AND expires_at>?`, expires.UnixMilli(), renewed.UnixMilli(), leaseID, replicaID, owner, renewed.UnixMilli())
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows != 1 {
		return errs.New(errs.Conflict, "replica_lease_lost", "Core Replica lease 已被释放或过期")
	}
	result, err = tx.ExecContext(ctx, `UPDATE res_replica SET version=version+1 WHERE id=? AND owner=? AND released_at IS NULL`, replicaID, owner)
	if err != nil {
		return err
	}
	if rows, rowsErr := result.RowsAffected(); rowsErr != nil || rows != 1 {
		if rowsErr != nil {
			return rowsErr
		}
		return errs.New(errs.Conflict, "replica_core_state_changed", "Core Replica 状态在续租期间已改变")
	}
	return nil
}

func encodeExcludes(values []string) string {
	b, _ := json.Marshal(values)
	return string(b)
}
