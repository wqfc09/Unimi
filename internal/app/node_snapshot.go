package app

import (
	"context"
	"encoding/json"
	"time"

	"github.com/wqfc09/unimi/core/contract/envelope"
	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	transportrole "github.com/wqfc09/unimi/core/contract/roles/transport"
	"github.com/wqfc09/unimi/core/core/authz"
)

// snapshotFetchDefinition is the source-side, internal-only operation. The
// producer is an explicit host/provider seam; no default implementation is
// allowed to claim that bytes were transferred.
func snapshotFetchDefinition(node string, resources host.ResourceReader, producer transportrole.SnapshotFetchProducer) op.Def {
	return op.Def{
		Name:        envelope.SnapshotFetch,
		Summary:     "通过已认证节点通道协调快照取件",
		Risk:        op.RiskWrite,
		Mode:        op.ModeSync,
		Idempotency: op.IdemNatural,
		Visibility:  op.VisInternal,
		Input:       transportrole.SnapshotFetchRequest{},
		Output:      transportrole.SnapshotFetchReceipt{},
		Resource: func(args any) []string {
			return []string{args.(transportrole.SnapshotFetchRequest).Workspace}
		},
		Timeout: 30 * time.Second,
		Handler: func(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
			request := args.(transportrole.SnapshotFetchRequest)
			if err := request.Validate(); err != nil {
				return nil, errs.New(errs.InvalidInput, "snapshot_fetch_request_invalid", "跨节点快照请求必须使用完整的逻辑引用")
			}
			identity := authz.Identity(ctx)
			if identity.ViaNode == "" || request.SourceNode != node || request.TargetNode != identity.ViaNode {
				return nil, errs.New(errs.PermissionDenied, "snapshot_fetch_peer_mismatch", "快照请求的来源或目标与已认证节点不一致")
			}
			if producer == nil {
				return nil, errs.New(errs.Unavailable, "cross_node_snapshot_transfer_unavailable", "当前来源节点没有可用的快照传输协调器")
			}
			if err := validateSnapshotFetchSource(ctx, node, resources, request); err != nil {
				return nil, err
			}
			receipt, err := producer.FetchSnapshot(ctx, request)
			if err != nil {
				return nil, err
			}
			if err := receipt.ValidateFor(request); err != nil {
				failure := errs.New(errs.UnknownOutcome, "snapshot_fetch_receipt_invalid", "快照传输协调器返回的回执与请求不一致")
				failure.SideEffect = errs.SideEffectPossible
				return nil, failure
			}
			return receipt, nil
		},
	}
}

// validateSnapshotFetchSource reads the Core resource projection before the
// provider seam. ResourceReader applies its ordinary read authorization, so a
// remote snapshot.fetch requires both the source Workspace's read permission
// and the operation's write permission; this path deliberately has no
// write-only bypass. A provider is never called for a foreign workspace, an
// abandoned snapshot, or a snapshot without the requested recorded revision.
func validateSnapshotFetchSource(ctx context.Context, node string, resources host.ResourceReader, request transportrole.SnapshotFetchRequest) error {
	if resources == nil {
		return errs.New(errs.Unavailable, "snapshot_fetch_source_unavailable", "来源节点资源登记尚未接入")
	}
	workspace, err := resources.Get(ctx, host.ResourceRef{Kind: string(ids.KindWorkspace), ID: request.Workspace})
	if err != nil {
		if failure := errs.Normalize(err); failure != nil && failure.Code == errs.PermissionDenied {
			return failure
		}
		return errs.Wrap(err, errs.Unavailable, "snapshot_fetch_source_unavailable", "无法读取快照来源 Workspace 权威登记")
	}
	if workspace.Node != node {
		return errs.New(errs.Precondition, "snapshot_fetch_source_mismatch", "快照来源节点不是 Workspace 当前权威节点")
	}
	snapshot, err := resources.Get(ctx, host.ResourceRef{Kind: string(ids.KindSnapshot), ID: request.Snapshot, Workspace: request.Workspace})
	if err != nil {
		if failure := errs.Normalize(err); failure != nil && failure.Code == errs.PermissionDenied {
			return failure
		}
		return errs.Wrap(err, errs.Unavailable, "snapshot_fetch_source_unavailable", "无法读取快照登记")
	}
	var snapshotData host.SnapshotData
	if err := json.Unmarshal(snapshot.Data, &snapshotData); err != nil {
		return errs.Wrap(err, errs.Unavailable, "snapshot_fetch_source_unavailable", "快照登记格式无效")
	}
	if snapshotData.Workspace != request.Workspace {
		return errs.New(errs.Conflict, "snapshot_fetch_snapshot_mismatch", "快照登记与请求 Workspace 不一致")
	}
	if snapshotData.Abandoned {
		return errs.New(errs.Precondition, "snapshot_fetch_snapshot_abandoned", "请求的快照已标记为 abandoned")
	}
	if snapshotData.SourceRevision == nil || *snapshotData.SourceRevision != request.Revision {
		return errs.New(errs.Conflict, "snapshot_fetch_revision_mismatch", "请求的 revision 与快照登记的 source revision 不一致")
	}
	return nil
}

// nodeSnapshotFetcher is the target-side adapter. It only sends logical
// request fields through peer.Channel and accepts a validated opaque receipt.
type nodeSnapshotFetcher struct {
	channels *nodeChannels
	wire     *snapshotWire
}

func (f nodeSnapshotFetcher) FetchSnapshot(ctx context.Context, request transportrole.SnapshotFetchRequest) (transportrole.SnapshotFetchReceipt, error) {
	if f.wire != nil {
		return transportrole.SnapshotFetchReceipt{}, errs.New(errs.Precondition, "work_required", "节点归档导入需要原始 Work")
	}
	if f.channels == nil {
		return transportrole.SnapshotFetchReceipt{}, errs.New(errs.Unavailable, "cross_node_snapshot_transfer_unavailable", "节点通道尚未接入")
	}
	if err := request.Validate(); err != nil {
		return transportrole.SnapshotFetchReceipt{}, errs.New(errs.InvalidInput, "snapshot_fetch_request_invalid", "跨节点快照请求必须使用完整的逻辑引用")
	}
	if request.TargetNode != f.channels.node {
		return transportrole.SnapshotFetchReceipt{}, errs.New(errs.Precondition, "snapshot_fetch_target_mismatch", "快照目标节点必须是当前 Storage 节点")
	}
	if request.SourceNode == f.channels.node {
		return transportrole.SnapshotFetchReceipt{}, errs.New(errs.Precondition, "snapshot_fetch_local_only", "本机来源不应经过节点传输")
	}
	if f.channels.syncPrincipal == "" {
		return transportrole.SnapshotFetchReceipt{}, errs.New(errs.Unavailable, "snapshot_fetch_principal_unavailable", "节点通道尚未准备来源主体")
	}
	channel, err := f.channels.connectionFor(ctx, request.SourceNode, "bulk")
	if err != nil {
		return transportrole.SnapshotFetchReceipt{}, err
	}
	return channel.CallSnapshotFetch(ctx, f.channels.syncPrincipal, request)
}

var _ transportrole.SnapshotFetcher = nodeSnapshotFetcher{}
