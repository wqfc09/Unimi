package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wqfc09/unimi/core/contract/envelope"
	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	tr "github.com/wqfc09/unimi/core/contract/roles/transport"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/obs"
	"github.com/wqfc09/unimi/core/core/resource/peer"
	restic "github.com/wqfc09/unimi/plugins/storage-restic"
)

type snapshotLookup struct {
	Workspace     string `json:"workspace"`
	Snapshot      string `json:"snapshot"`
	ReuseRevision string `json:"reuse_revision,omitempty"`
}
type snapshotInspection struct {
	host.Resource
	ReuseAllowed bool `json:"reuse_allowed,omitempty"`
}

// 只向已委托读取的相邻节点返回本机权威登记。禁止经第三个节点代查。
func snapshotInspectDefinition(node string, reader host.ResourceReader, policy authz.Authorizer) op.Def {
	return op.Def{Name: envelope.SnapshotInspect, Summary: "核对来源节点的固定快照登记", Visibility: op.VisInternal, Mode: op.ModeSync, Risk: op.RiskRead, Idempotency: op.IdemNatural, Input: snapshotLookup{}, Output: snapshotInspection{},
		Resource: func(args any) []string { return []string{args.(snapshotLookup).Workspace} },
		Handler: func(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
			in := args.(snapshotLookup)
			if authz.Identity(ctx).ViaNode == "" {
				return nil, errs.New(errs.PermissionDenied, "snapshot_peer_required", "只接受已配对节点的快照查询")
			}
			item, err := reader.Get(ctx, host.ResourceRef{Kind: "snapshot", Workspace: in.Workspace, ID: in.Snapshot})
			if err != nil {
				return nil, err
			}
			if item.Node != node {
				return nil, errs.New(errs.Precondition, "snapshot_authority_required", "须从工作区权威节点核对快照")
			}
			if in.ReuseRevision != "" {
				// 已有本地副本也须通过与首次取件相同的读写委托。
				if err := policy.Check(ctx, authz.Request{Node: node, Operation: envelope.SnapshotFetch, Risk: op.RiskWrite, Resources: []string{in.Workspace}}); err != nil {
					return nil, err
				}
				var data host.SnapshotData
				if json.Unmarshal(item.Data, &data) != nil || data.Workspace != in.Workspace || data.Abandoned || data.SourceRevision == nil || *data.SourceRevision != in.ReuseRevision {
					return nil, errs.New(errs.Conflict, "snapshot_fetch_revision_mismatch", "不能复用其他版本或已放弃的快照")
				}
			}
			return snapshotInspection{Resource: item, ReuseAllowed: in.ReuseRevision != ""}, nil
		}}
}

type snapshotReader struct {
	host.ResourceReader
	links atomic.Pointer[nodeChannels]
}

func (r *snapshotReader) Get(ctx context.Context, ref host.ResourceRef) (host.Resource, error) {
	links := r.links.Load()
	if ref.Kind != "snapshot" || links == nil || authz.Identity(ctx).ViaNode != "" {
		return r.ResourceReader.Get(ctx, ref)
	}
	ws, err := r.ResourceReader.Get(ctx, host.ResourceRef{Kind: "workspace", ID: ref.Workspace})
	if err != nil {
		return host.Resource{}, err
	}
	if ws.Node == links.node || ws.Node == "" {
		return r.ResourceReader.Get(ctx, ref)
	}
	raw, err := json.Marshal(snapshotLookup{Workspace: ref.Workspace, Snapshot: ref.ID})
	if err != nil {
		return host.Resource{}, err
	}
	res := links.call(ctx, nodeCallRequest{Target: ws.Node, Request: op.Request{Name: envelope.SnapshotInspect, Args: raw}})
	if res.Err != nil {
		return host.Resource{}, res.Err
	}
	var item host.Resource
	if !decodeWorkspaceData(res.Data, &item) || item.Node != ws.Node || item.Kind != ref.Kind || item.ID != ref.ID {
		return host.Resource{}, errs.New(errs.Conflict, "snapshot_reference_mismatch", "来源快照登记与请求不符")
	}
	return item, nil
}

// 每条传输仅存在于原始信封和同一条已认证连接的存续期内。
type snapshotWire struct {
	store     *restic.Store
	flows     sync.Map
	preparing sync.Map
}
type snapshotKey struct {
	conn *peer.Channel
	id   string
}
type snapshotFlow struct {
	ctx    context.Context
	frames chan tr.TransferFrame
}

func (s *snapshotWire) receive(ctx context.Context, frame tr.TransferFrame) error {
	value, ok := s.flows.Load(snapshotKey{peer.TransferChannel(ctx), frame.TransferID})
	if !ok {
		return nil
	} // 已取消的任务可能还有在途帧。
	flow := value.(*snapshotFlow)
	select {
	case flow.frames <- frame:
		return nil
	case <-flow.ctx.Done():
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// FetchSnapshot 在来源节点执行，等待目标在自己的 Work 下完成导入后再返回成功。
func (s *snapshotWire) FetchSnapshot(ctx context.Context, in tr.SnapshotFetchRequest) (tr.SnapshotFetchReceipt, error) {
	var empty tr.SnapshotFetchReceipt
	conn := peer.TransferChannel(ctx)
	id := "tr_" + string(obs.Context(ctx).Op)
	if conn == nil || conn.Session().Node != in.TargetNode || id == "tr_" {
		return empty, errs.New(errs.PermissionDenied, "snapshot_channel_required", "缺少来源请求的已认证通道")
	}
	// 同一请求的待领取归档只有一个槽位，领取后即可并发发送。
	if _, busy := s.preparing.LoadOrStore(in, struct{}{}); busy {
		return empty, errs.New(errs.Conflict, "snapshot_export_busy", "同一快照正在为该节点生成归档")
	}
	desc, err := s.store.DescribeTransfer(ctx, in)
	if err != nil {
		s.preparing.Delete(in)
		return empty, err
	}
	deadline, _ := ctx.Deadline()
	ledger := tr.NewSnapshotTransferCoordinator()
	offer, err := ledger.IssueOffer(id, in, desc, deadline, time.Now())
	if err != nil {
		s.preparing.Delete(in)
		return empty, err
	}
	stream, err := s.store.OpenTransfer(ctx, offer)
	s.preparing.Delete(in)
	if err != nil {
		return empty, err
	}
	defer stream.Close()
	if err := ledger.Start(id, time.Now()); err != nil {
		return empty, err
	}
	key := snapshotKey{conn, id}
	flow := &snapshotFlow{ctx, make(chan tr.TransferFrame, 1)}
	if _, busy := s.flows.LoadOrStore(key, flow); busy {
		return empty, errs.New(errs.Conflict, "snapshot_transfer_busy", "该操作已有在途传输")
	}
	defer s.flows.Delete(key)
	data, err := json.Marshal(offer)
	if err != nil {
		return empty, err
	}
	frame := tr.TransferFrame{TransferID: id, Kind: tr.TransferFrameOffer, Payload: data}
	if err := conn.SendTransferFrame(ctx, frame); err != nil {
		return empty, err
	}
	buf := make([]byte, 256<<10)
	for {
		n, err := stream.Read(buf)
		if n > 0 {
			frame.Kind = tr.TransferFrameChunk
			frame.Seq++
			frame.Payload = buf[:n]
			if sendErr := conn.SendTransferFrame(ctx, frame); sendErr != nil {
				return empty, sendErr
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return empty, err
		}
	}
	frame.Kind = tr.TransferFrameEOF
	frame.Payload = nil
	frame.Seq++
	if err := conn.SendTransferFrame(ctx, frame); err != nil {
		return empty, err
	}
	select {
	case ack := <-flow.frames:
		if ack.Kind != tr.TransferFrameEOF || ack.Seq != frame.Seq {
			return empty, errs.New(errs.UnknownOutcome, "snapshot_import_unconfirmed", "目标导入未确认")
		}
	case <-ctx.Done():
		return empty, errs.New(errs.UnknownOutcome, "snapshot_import_unconfirmed", "等待目标导入回执超时")
	}
	receipt := tr.SnapshotFetchReceipt{Workspace: in.Workspace, Snapshot: in.Snapshot, SourceNode: in.SourceNode, TargetNode: in.TargetNode, Revision: in.Revision, TransferID: id, Provider: offer.Provider, ArtifactRef: id, SizeBytes: offer.SizeBytes, DigestSHA256: offer.DigestSHA256, FetchedAt: time.Now().UTC()}
	return receipt, ledger.Complete(id, receipt)
}

// 本地接收者只接受与准备请求、信封操作号和节点连接同时匹配的帧。
func (f nodeSnapshotFetcher) FetchSnapshotWithWork(ctx context.Context, in tr.SnapshotFetchRequest, w host.WorkHandle) (tr.SnapshotFetchReceipt, error) {
	var empty tr.SnapshotFetchReceipt
	if f.wire == nil {
		return f.FetchSnapshot(ctx, in)
	}
	p := authz.Identity(ctx)
	if err := (authz.LocalPolicy{}).Check(ctx, authz.Request{Operation: envelope.SnapshotFetch, Risk: op.RiskWrite, Resources: []string{in.Workspace}}); err != nil {
		return empty, err
	}
	if p.ViaNode != "" || p.ID == "" || w == nil || f.channels == nil || in.TargetNode != f.channels.node {
		return empty, errs.New(errs.PermissionDenied, "snapshot_local_work_required", "需要当前目标节点的本地任务和主体")
	}
	ctx, cancel := context.WithTimeout(ctx, 55*time.Second)
	defer cancel()
	existing, found, err := f.wire.store.VerifiedLocalTransfer(ctx, in)
	if err != nil {
		return empty, err
	}
	if found {
		raw, err := json.Marshal(snapshotLookup{Workspace: in.Workspace, Snapshot: in.Snapshot, ReuseRevision: in.Revision})
		if err != nil {
			return empty, err
		}
		res := f.channels.call(ctx, nodeCallRequest{Target: in.SourceNode, Request: op.Request{Name: envelope.SnapshotInspect, Args: raw}})
		if res.Err != nil {
			return empty, res.Err
		}
		var reply snapshotInspection
		if !decodeWorkspaceData(res.Data, &reply) || !reply.ReuseAllowed || reply.ID != in.Snapshot || reply.Node != in.SourceNode || reply.Kind != "snapshot" {
			return empty, errs.New(errs.PermissionDenied, "snapshot_reuse_denied", "来源未确认快照复用")
		}
		return existing, nil
	}
	conn, err := f.channels.connectionFor(ctx, in.SourceNode, "bulk")
	if err != nil {
		return empty, err
	}
	operation := ids.NewOp()
	key := snapshotKey{conn, "tr_" + string(operation)}
	flow := &snapshotFlow{ctx, make(chan tr.TransferFrame, 2)}
	f.wire.flows.Store(key, flow)
	defer f.wire.flows.Delete(key)
	type response struct {
		receipt tr.SnapshotFetchReceipt
		err     error
	}
	done := make(chan response, 1)
	go func() {
		r, e := conn.CallBoundSnapshotFetch(ctx, p.ID, in, operation)
		done <- response{r, e}
	}()
	var offer tr.SnapshotTransferOffer
	var local tr.SnapshotFetchReceipt
	var next uint64
	var received int64
	var pipe *io.PipeWriter
	var imported chan response
	defer func() {
		if pipe != nil {
			pipe.CloseWithError(context.Canceled)
			cancel()
			<-imported
		}
	}()
	for {
		select {
		case result := <-done:
			if result.err != nil {
				if local.TransferID != "" {
					return empty, unconfirmedImport()
				}
				return empty, result.err
			}
			if local.TransferID == "" || result.receipt.TransferID != local.TransferID || result.receipt.DigestSHA256 != local.DigestSHA256 || result.receipt.SizeBytes != local.SizeBytes {
				return empty, unconfirmedImport()
			}
			return local, nil
		case <-ctx.Done():
			if local.TransferID != "" {
				return empty, unconfirmedImport()
			}
			return empty, ctx.Err()
		case frame := <-flow.frames:
			if frame.Seq != next || local.TransferID != "" {
				return empty, errors.New("快照传输序号不连续")
			}
			next++
			switch frame.Kind {
			case tr.TransferFrameOffer:
				if frame.Seq != 0 || json.Unmarshal(frame.Payload, &offer) != nil || offer.Validate(time.Now()) != nil || offer.Request != in || offer.TransferID != key.id || offer.Provider != "restic" || offer.TransferMode != tr.TransferModeArchiveStream {
					return empty, errors.New("快照传输声明不符")
				}
				reader, writer := io.Pipe()
				pipe = writer
				imported = make(chan response, 1)
				go func() {
					defer reader.Close()
					r, e := f.wire.store.ImportTransferWithWork(ctx, offer, reader, w)
					imported <- response{r, e}
				}()
			case tr.TransferFrameChunk:
				if pipe == nil || len(frame.Payload) == 0 || int64(len(frame.Payload)) > offer.SizeBytes-received {
					return empty, errors.New("快照分块长度无效")
				}
				if _, err := pipe.Write(frame.Payload); err != nil {
					return empty, err
				}
				received += int64(len(frame.Payload))
			case tr.TransferFrameEOF:
				if pipe == nil || received != offer.SizeBytes {
					return empty, errors.New("快照数据不完整")
				}
				pipe.Close()
				pipe = nil
				result := <-imported
				if result.err != nil {
					_ = conn.SendTransferFrame(ctx, tr.TransferFrame{TransferID: key.id, Kind: tr.TransferFrameAbort, Seq: frame.Seq})
					return empty, result.err
				}
				local = result.receipt
				if local.ValidateFor(in) != nil || local.TransferID != key.id {
					return empty, errs.New(errs.UnknownOutcome, "snapshot_import_unconfirmed", "目标存储回执无效")
				}
				if err := conn.SendTransferFrame(ctx, frame); err != nil {
					return empty, unconfirmedImport()
				}
			default:
				return empty, errors.New("来源取消了传输")
			}
		}
	}
}

// 仅为宿主明确选中的 restic 位置接入默认传输。
func selectedSnapshotWire(modules []host.Module, provider string) *snapshotWire {
	for _, module := range modules {
		if store, ok := module.(*restic.Store); ok && store.Manifest().ID == provider {
			return &snapshotWire{store: store}
		}
	}
	return nil
}

func unconfirmedImport() *errs.Error {
	failure := errs.New(errs.UnknownOutcome, "snapshot_import_unconfirmed", "目标已导入，来源未确认，请核对原任务")
	failure.SideEffect = errs.SideEffectPossible
	return failure
}
