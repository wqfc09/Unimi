package files

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/roles/replica"
	"github.com/wqfc09/unimi/core/contract/roles/snapshot"
	transportrole "github.com/wqfc09/unimi/core/contract/roles/transport"
)

// ReconcileSnapshotForStorage turns the pure presence decision into the
// existing explicit fetch seam. Locate and stale remain control-plane
// outcomes; they never trigger network activity. A fetch is issued only for
// a fresh, verified presence selected by snapshot.Reconcile.
func (m *CheckoutManager) ReconcileSnapshotForStorage(ctx context.Context, in snapshot.ReconcileRequest) (snapshot.ReconcileResult, transportrole.SnapshotFetchReceipt, error) {
	decision, err := snapshot.Reconcile(in)
	if err != nil {
		return snapshot.ReconcileResult{}, transportrole.SnapshotFetchReceipt{}, errs.New(errs.InvalidInput, "snapshot_reconcile_request_invalid", "快照对账请求无效")
	}
	if decision.Action != snapshot.ReconcileFetch {
		return decision, transportrole.SnapshotFetchReceipt{}, nil
	}
	if decision.Source == nil || decision.Source.Presence.Node == "" {
		return decision, transportrole.SnapshotFetchReceipt{}, errs.New(errs.Conflict, "snapshot_reconcile_source_missing", "快照对账已选择 fetch，但来源事实不完整")
	}
	if m.node == "" {
		return decision, transportrole.SnapshotFetchReceipt{}, errs.New(errs.Unavailable, "snapshot_reconcile_target_unbound", "快照对账需要绑定当前目标 Storage 节点")
	}
	if decision.Source.Presence.Node == m.node {
		return decision, transportrole.SnapshotFetchReceipt{}, errs.New(errs.Precondition, "snapshot_reconcile_local_source", "快照来源与目标节点相同，应该提供本地 presence")
	}
	receipt, err := m.FetchSnapshotForStorage(ctx, transportrole.SnapshotFetchRequest{
		Workspace: in.Workspace, Snapshot: in.Snapshot,
		Revision:   decision.Source.Presence.Revision,
		SourceNode: decision.Source.Presence.Node, TargetNode: m.node,
	})
	if err != nil {
		return decision, transportrole.SnapshotFetchReceipt{}, err
	}
	return decision, receipt, nil
}

// FetchSnapshotForStorage performs only the explicit cross-Node transfer
// boundary. The fetcher must materialize the logical snapshot in the target
// Storage provider before a checkout or Replica is prepared.
func (m *CheckoutManager) FetchSnapshotForStorage(ctx context.Context, in transportrole.SnapshotFetchRequest) (transportrole.SnapshotFetchReceipt, error) {
	return m.fetchSnapshot(ctx, in, nil)
}

// 导入必须归属于本次准备的 Work，避免把 Work 绑定到共享的节点连接上。
func (m *CheckoutManager) fetchSnapshot(ctx context.Context, in transportrole.SnapshotFetchRequest, w host.WorkHandle) (transportrole.SnapshotFetchReceipt, error) {
	if err := in.Validate(); err != nil {
		return transportrole.SnapshotFetchReceipt{}, errs.New(errs.InvalidInput, "snapshot_fetch_request_invalid", "跨节点快照请求必须使用完整的逻辑引用")
	}
	if err := contextError(ctx); err != nil {
		return transportrole.SnapshotFetchReceipt{}, err
	}
	if m.node != "" && in.TargetNode != m.node {
		return transportrole.SnapshotFetchReceipt{}, errs.New(errs.Precondition, "snapshot_fetch_target_mismatch", "快照目标节点必须是当前 Storage 节点")
	}
	if m.snapshotFetch == nil {
		return transportrole.SnapshotFetchReceipt{}, errs.New(errs.Unavailable, "cross_node_snapshot_transfer_unavailable", "当前没有可用的跨节点快照传输实现")
	}
	var receipt transportrole.SnapshotFetchReceipt
	var err error
	if fetcher, ok := m.snapshotFetch.(interface {
		FetchSnapshotWithWork(context.Context, transportrole.SnapshotFetchRequest, host.WorkHandle) (transportrole.SnapshotFetchReceipt, error)
	}); ok && w != nil {
		receipt, err = fetcher.FetchSnapshotWithWork(ctx, in, w)
	} else {
		receipt, err = m.snapshotFetch.FetchSnapshot(ctx, in)
	}
	if err != nil {
		return transportrole.SnapshotFetchReceipt{}, err
	}
	if err := receipt.ValidateFor(in); err != nil {
		return transportrole.SnapshotFetchReceipt{}, errs.New(errs.Conflict, "snapshot_fetch_receipt_invalid", "跨节点快照回执与请求或版本不一致")
	}
	return receipt, nil
}

// ReplicaPreparationRequest binds a remote Snapshot fetch to the target
// Storage slot's existing checkout and Replica materializer. It intentionally
// carries no lease or secret; those remain owned by the existing Core/provider
// flow.
type ReplicaPreparationRequest struct {
	Workspace  string
	Snapshot   string
	Revision   string
	SourceNode string
	TargetNode string
	Owner      string
	CheckoutID string
}

// PrepareReplicaOnStorage 以登记的固定快照版本完成跨节点取件和副本准备。
func (m *CheckoutManager) PrepareReplicaOnStorage(ctx context.Context, in ReplicaPreparationRequest, w host.WorkHandle) (replica.BaselineReceipt, replica.ReplicaReceipt, error) {
	if err := validateReplicaPreparationRequest(in); err != nil {
		return replica.BaselineReceipt{}, replica.ReplicaReceipt{}, err
	}
	if w == nil {
		return replica.BaselineReceipt{}, replica.ReplicaReceipt{}, errs.New(errs.Precondition, "work_required", "跨节点取件恢复必须绑定原始 Work")
	}
	if m.node != "" && in.TargetNode != m.node {
		return replica.BaselineReceipt{}, replica.ReplicaReceipt{}, errs.New(errs.Precondition, "snapshot_fetch_target_mismatch", "Replica 目标节点必须是当前 Storage 节点")
	}
	if err := m.validateSnapshotSourceNode(ctx, in.Workspace, in.SourceNode); err != nil {
		return replica.BaselineReceipt{}, replica.ReplicaReceipt{}, err
	}
	if err := m.requireSnapshotRevision(ctx, in.Workspace, in.Snapshot, in.Revision); err != nil {
		return replica.BaselineReceipt{}, replica.ReplicaReceipt{}, err
	}
	request := CheckoutRequest{ID: in.CheckoutID, Workspace: in.Workspace, Snapshot: in.Snapshot, Requester: in.Owner}
	checkout, err := m.record(ctx, request.ID)
	if errors.Is(err, sql.ErrNoRows) {
		if _, err := m.fetchSnapshot(ctx, transportrole.SnapshotFetchRequest{Workspace: in.Workspace, Snapshot: in.Snapshot, Revision: in.Revision, SourceNode: in.SourceNode, TargetNode: in.TargetNode}, w); err != nil {
			return replica.BaselineReceipt{}, replica.ReplicaReceipt{}, err
		}
		checkout, err = m.checkout(ctx, request, w, true)
	}
	if err != nil {
		return replica.BaselineReceipt{}, replica.ReplicaReceipt{}, err
	}
	checkout, err = m.reuse(request, checkout)
	if err != nil {
		return replica.BaselineReceipt{}, replica.ReplicaReceipt{}, err
	}
	return m.prepareReplicaAtRevision(ctx, checkout, in.Revision, w)
}

func (m *CheckoutManager) validateSnapshotSourceNode(ctx context.Context, workspace, sourceNode string) error {
	resource, err := m.resources.Get(ctx, host.ResourceRef{Kind: string(ids.KindWorkspace), ID: workspace})
	if err != nil {
		return errs.Wrap(err, errs.Unavailable, "snapshot_fetch_source_unavailable", "无法读取快照来源 Workspace 权威登记")
	}
	// Resource.Node is the Core authority fact. An empty value is retained for
	// older local fixtures; it cannot authorize a different source by itself.
	if resource.Node != "" && resource.Node != sourceNode {
		return errs.New(errs.Precondition, "snapshot_fetch_source_mismatch", "快照来源节点不是 Workspace 当前权威节点")
	}
	return nil
}

func validateReplicaPreparationRequest(in ReplicaPreparationRequest) error {
	for _, field := range []struct {
		name, value string
	}{
		{"workspace", in.Workspace},
		{"snapshot", in.Snapshot},
		{"revision", in.Revision},
		{"source_node", in.SourceNode},
		{"target_node", in.TargetNode},
		{"owner", in.Owner},
		{"checkout_id", in.CheckoutID},
	} {
		if strings.TrimSpace(field.value) == "" {
			return errs.New(errs.InvalidInput, "replica_preparation_request_invalid", "跨节点 Replica 准备需要完整的逻辑引用").With("field", field.name)
		}
	}
	if in.SourceNode == in.TargetNode {
		return errs.New(errs.Precondition, "replica_preparation_local_only", "跨节点 Replica 准备要求不同的来源与目标节点")
	}
	return validateCheckoutRequest(CheckoutRequest{ID: in.CheckoutID, Workspace: in.Workspace, Snapshot: in.Snapshot, Requester: in.Owner})
}

func (m *CheckoutManager) boundSnapshotRevision(ctx context.Context, workspace, snapshotID string) (string, error) {
	data, err := m.registeredSnapshot(ctx, workspace, snapshotID)
	if err != nil {
		return "", err
	}
	if data.SourceRevision == nil || *data.SourceRevision == "" {
		return "", errs.New(errs.Unavailable, "replica_snapshot_revision_unbound", "指定快照缺少可信固定源版本，当前只可普通取件")
	}
	return *data.SourceRevision, nil
}

func (m *CheckoutManager) requireSnapshotRevision(ctx context.Context, workspace, snapshotID, expected string) error {
	revision, err := m.boundSnapshotRevision(ctx, workspace, snapshotID)
	if err != nil {
		return err
	}
	if revision != expected {
		return errs.New(errs.Conflict, "replica_source_changed", "请求版本与指定快照的固定源版本不一致").With("requested_revision", expected).With("snapshot_revision", revision)
	}
	return nil
}

func (m *CheckoutManager) prepareReplicaAtRevision(ctx context.Context, checkout CheckoutRecord, revision string, w host.WorkHandle) (replica.BaselineReceipt, replica.ReplicaReceipt, error) {
	provider := m.Materializer()
	baseline, err := provider.Baseline(ctx, replica.BaselineInput{Workspace: checkout.Workspace, Source: checkout.Snapshot, Revision: revision, Owner: checkout.Requester})
	if err != nil {
		return replica.BaselineReceipt{}, replica.ReplicaReceipt{}, err
	}
	request := replica.MaterializeInput{BaselineID: baseline.BaselineID, ReplicaID: checkout.replicaID, Owner: checkout.Requester, Work: w, CheckoutID: checkout.ID, Mode: materializerMode}
	if request.ReplicaID == "" {
		request.ReplicaID = newOpaqueID("rep_")
	} else {
		// 复用绑定只读取原 Work 的结果，新 Work 不接管或覆盖其归属。
		request.Work = nil
		if err := m.store.DB().QueryRowContext(ctx, `SELECT coalesce(work_ref,'') FROM p_filesystem_replica WHERE id=? AND owner=? AND baseline_id=?`, request.ReplicaID, request.Owner, request.BaselineID).Scan(&request.WorkRef); errors.Is(err, sql.ErrNoRows) {
			return baseline, replica.ReplicaReceipt{}, errs.New(errs.Conflict, "checkout_replica_binding_changed", "原取件副本的归属或基线已改变")
		} else if err != nil {
			return baseline, replica.ReplicaReceipt{}, errs.Wrap(err, errs.Unavailable, "replica_binding_unavailable", "无法读取取件副本的原始 Work")
		}
	}
	receipt, err := provider.Materialize(ctx, request)
	if err != nil {
		failure := errs.Normalize(err)
		if failure != nil && (failure.Code == errs.UnknownOutcome || failure.SideEffect != errs.SideEffectNone) {
			if receipt.ReplicaID == "" {
				receipt = replica.ReplicaReceipt{ReplicaID: request.ReplicaID, BaselineID: baseline.BaselineID, Owner: request.Owner, Provider: materializerProvider, Materializer: materializerRole, PathRef: request.ReplicaID, Handle: request.ReplicaID, State: "unknown"}
			} else {
				receipt.State = "unknown"
			}
		}
		return baseline, receipt, err
	}
	return baseline, receipt, nil
}
