package restic

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/roles/snapshot"
	transportrole "github.com/wqfc09/unimi/core/contract/roles/transport"
	"github.com/wqfc09/unimi/core/contract/roles/transport/archive"
)

// DescribeTransfer materializes an archive_stream artifact. The temporary
// artifact is retained until OpenTransfer consumes it.
func (s *Store) DescribeTransfer(ctx context.Context, request transportrole.SnapshotFetchRequest) (transportrole.SnapshotTransferDescription, error) {
	if err := request.Validate(); err != nil {
		return transportrole.SnapshotTransferDescription{}, errs.New(errs.InvalidInput, "snapshot_transfer_request_invalid", "快照传输请求格式无效")
	}
	info, err := s.Observe(ctx, request.Workspace, request.Snapshot)
	if err != nil {
		return transportrole.SnapshotTransferDescription{}, err
	}
	root, err := os.MkdirTemp("", "unimi-restic-transfer-")
	if err != nil {
		return transportrole.SnapshotTransferDescription{}, errs.New(errs.Unavailable, "transfer_temp_unavailable", "无法创建快照传输临时目录")
	}
	keep := false
	defer func() {
		if !keep {
			_ = os.RemoveAll(root)
		}
	}()
	sourceDir := filepath.Join(root, "source")
	if err := os.MkdirAll(sourceDir, 0o700); err != nil {
		return transportrole.SnapshotTransferDescription{}, errs.New(errs.Unavailable, "transfer_temp_unavailable", "无法创建快照恢复目录")
	}
	if _, err := s.run(ctx, request.Workspace, nil, "", false, "restore", snapshotNativeID(info.NativeID), "--target", sourceDir, "--verify", "--no-lock"); err != nil {
		return transportrole.SnapshotTransferDescription{}, err
	}
	if err := verifyTransferRevision(ctx, sourceDir, request.Revision); err != nil {
		return transportrole.SnapshotTransferDescription{}, err
	}
	archivePath := filepath.Join(root, "payload.tar.zst")
	f, err := os.Create(archivePath)
	if err != nil {
		return transportrole.SnapshotTransferDescription{}, errs.New(errs.Unavailable, "transfer_archive_unavailable", "无法创建快照传输归档")
	}
	digest, archiveErr := archive.CreateTarZstd(ctx, f, sourceDir)
	closeErr := f.Close()
	if archiveErr != nil {
		return transportrole.SnapshotTransferDescription{}, archiveErr
	}
	if closeErr != nil {
		return transportrole.SnapshotTransferDescription{}, errs.New(errs.Unavailable, "transfer_archive_unavailable", "无法关闭快照传输归档")
	}
	now := time.Now()
	if err := s.transfers.clear(now); err != nil {
		return transportrole.SnapshotTransferDescription{}, err
	}
	cache := &s.transfers
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.pending == nil {
		cache.pending = make(map[transportrole.SnapshotFetchRequest]*transferArtifact)
	}
	if old := cache.pending[request]; old != nil {
		if err := os.RemoveAll(old.root); err != nil {
			return transportrole.SnapshotTransferDescription{}, errs.New(errs.Unavailable, "transfer_cleanup_failed", "无法清理旧归档")
		}
	}
	cache.pending[request] = &transferArtifact{root: root, path: archivePath, digest: digest, created: now}
	keep = true
	return transportrole.SnapshotTransferDescription{Provider: "restic", SizeBytes: digest.SizeBytes, DigestSHA256: digest.DigestSHA256, TransferMode: transportrole.TransferModeArchiveStream}, nil
}

func (s *Store) OpenTransfer(ctx context.Context, offer transportrole.SnapshotTransferOffer) (io.ReadCloser, error) {
	if !offer.ExpiresAt.IsZero() && !offer.ExpiresAt.After(time.Now()) {
		return nil, errs.New(errs.Unavailable, "transfer_offer_expired", "快照传输授权已过期")
	}
	if err := offer.Validate(time.Now()); err != nil {
		return nil, errs.New(errs.InvalidInput, "snapshot_transfer_offer_invalid", "快照传输授权无效")
	}
	if offer.Provider != "restic" || (offer.TransferMode != "" && offer.TransferMode != transportrole.TransferModeArchiveStream) {
		return nil, errs.New(errs.Precondition, "restic_archive_mode_required", "restic 传输需要 archive_stream 模式")
	}
	if err := s.transfers.clear(time.Now()); err != nil {
		return nil, err
	}
	cache := &s.transfers
	cache.mu.Lock()
	artifact := cache.pending[offer.Request]
	if artifact == nil || artifact.digest.SizeBytes != offer.SizeBytes || artifact.digest.DigestSHA256 != offer.DigestSHA256 {
		cache.mu.Unlock()
		return nil, errs.New(errs.Conflict, "transfer_artifact_mismatch", "传输归档与授权中的摘要不一致")
	}
	delete(cache.pending, offer.Request)
	cache.mu.Unlock()
	if ctx != nil {
		select {
		case <-ctx.Done():
			_ = os.RemoveAll(artifact.root)
			return nil, errs.New(errs.Cancelled, "restic_transfer_cancelled", "快照传输已取消")
		default:
		}
	}
	f, err := os.Open(artifact.path)
	if err != nil {
		_ = os.RemoveAll(artifact.root)
		return nil, errs.New(errs.Unavailable, "transfer_archive_unavailable", "无法打开快照传输归档")
	}
	return &transferReadCloser{ReadCloser: f, cleanup: func() { _ = os.RemoveAll(artifact.root) }}, nil
}

// ImportTransfer requires a durable WorkHandle for the target backup.
func (s *Store) ImportTransfer(context.Context, transportrole.SnapshotTransferOffer, io.Reader) (transportrole.SnapshotFetchReceipt, error) {
	return transportrole.SnapshotFetchReceipt{}, errs.New(errs.Precondition, "restic_transfer_work_handle_required", "restic 流导入必须由带 WorkHandle 的宿主操作调用")
}

// ImportTransferWithWork verifies/extracts archive_stream, then delegates the
// real write to Push so Intent, Outcome, cancellation and unknown outcome are
// handled by the existing restic mutation path.
func (s *Store) ImportTransferWithWork(ctx context.Context, offer transportrole.SnapshotTransferOffer, src io.Reader, w host.WorkHandle) (transportrole.SnapshotFetchReceipt, error) {
	if !offer.ExpiresAt.IsZero() && !offer.ExpiresAt.After(time.Now()) {
		return transportrole.SnapshotFetchReceipt{}, errs.New(errs.Unavailable, "transfer_offer_expired", "快照传输授权已过期")
	}
	if err := offer.Validate(time.Now()); err != nil {
		return transportrole.SnapshotFetchReceipt{}, errs.New(errs.InvalidInput, "snapshot_transfer_offer_invalid", "快照传输授权无效")
	}
	if offer.Provider != "restic" || (offer.TransferMode != "" && offer.TransferMode != transportrole.TransferModeArchiveStream) {
		return transportrole.SnapshotFetchReceipt{}, errs.New(errs.Precondition, "restic_archive_mode_required", "restic 传输需要 archive_stream 模式")
	}
	if src == nil {
		return transportrole.SnapshotFetchReceipt{}, errs.New(errs.InvalidInput, "transfer_stream_required", "快照传输流不能为空")
	}
	if w == nil {
		return transportrole.SnapshotFetchReceipt{}, workRequired()
	}
	root, err := os.MkdirTemp("", "unimi-restic-import-")
	if err != nil {
		return transportrole.SnapshotFetchReceipt{}, errs.New(errs.Unavailable, "transfer_temp_unavailable", "无法创建快照导入临时目录")
	}
	defer os.RemoveAll(root)
	if err := archive.ExtractTarZstd(ctx, src, root, archive.Digest{SizeBytes: offer.SizeBytes, DigestSHA256: offer.DigestSHA256}); err != nil {
		if ctx != nil && ctx.Err() != nil {
			return transportrole.SnapshotFetchReceipt{}, errs.New(errs.Cancelled, "restic_transfer_cancelled", "快照传输已取消")
		}
		return transportrole.SnapshotFetchReceipt{}, errs.New(errs.InvalidInput, "transfer_archive_invalid", "快照传输归档校验失败")
	}
	if err := verifyTransferRevision(ctx, root, offer.Request.Revision); err != nil {
		return transportrole.SnapshotFetchReceipt{}, err
	}
	info, err := s.Push(ctx, offer.Request.Workspace, root, snapshot.SnapMeta{Workspace: offer.Request.Workspace, Snapshot: offer.Request.Snapshot, Kind: "plain"}, w)
	// 另一实例可能已经导入同号快照。只复用经还原核对的同一版本。
	if err != nil && errs.Normalize(err).Reason == "snapshot_exists" {
		info, err = s.verifiedTransferSnapshot(ctx, offer.Request)
	}
	if err != nil {
		return transportrole.SnapshotFetchReceipt{}, err
	}
	return transportrole.SnapshotFetchReceipt{TransferID: offer.TransferID, Workspace: offer.Request.Workspace, Snapshot: offer.Request.Snapshot, Revision: offer.Request.Revision, SourceNode: offer.Request.SourceNode, TargetNode: offer.Request.TargetNode, Provider: "restic", ArtifactRef: info.NativeID, SizeBytes: offer.SizeBytes, DigestSHA256: offer.DigestSHA256, FetchedAt: time.Now().UTC()}, nil
}

var _ transportrole.SnapshotTransferProvider = (*Store)(nil)

// ObjectCopyPlan records the safe preflight result for restic_object_copy.
// The cross-Node transport contract deliberately carries no repository path or
// credential, so a Store cannot execute restic copy from an offer alone.
type ObjectCopyPlan struct {
	Supported  bool
	Reason     string
	SourceNode string
	TargetNode string
	Endpoint   *transportrole.ProviderEndpoint
	Missing    *transportrole.MissingObjectPlan
}

// PlanObjectCopyWithEndpoint accepts only a node-local route handle and an
// already computed object delta. It still does not execute restic copy; the
// target provider must resolve the handle and credentials locally.
func (s *Store) PlanObjectCopyWithEndpoint(ctx context.Context, offer transportrole.SnapshotTransferOffer, endpoint transportrole.ProviderEndpoint, missing transportrole.MissingObjectPlan) (ObjectCopyPlan, error) {
	plan, err := s.PlanObjectCopy(ctx, offer)
	if err != nil {
		return ObjectCopyPlan{}, err
	}
	if err := endpoint.Validate(time.Now()); err != nil {
		return ObjectCopyPlan{}, errs.New(errs.InvalidInput, "provider_endpoint_invalid", "来源节点 provider 端点无效或已过期")
	}
	if endpoint.Node != offer.Request.SourceNode || endpoint.Provider != offer.Provider {
		return ObjectCopyPlan{}, errs.New(errs.InvalidInput, "provider_endpoint_binding_invalid", "provider 端点未绑定来源节点或 provider")
	}
	if err := missing.Validate(); err != nil {
		return ObjectCopyPlan{}, errs.New(errs.InvalidInput, "missing_object_plan_invalid", "restic 缺失对象计划无效")
	}
	if missing.Snapshot != offer.Request.Snapshot || missing.ChunkerParams == "" {
		return ObjectCopyPlan{}, errs.New(errs.InvalidInput, "missing_object_plan_binding_invalid", "缺失对象计划未绑定目标快照")
	}
	plan.Supported = true
	plan.Reason = "provider_endpoint_and_missing_plan_ready"
	plan.Endpoint = &endpoint
	plan.Missing = &missing
	return plan, nil
}

// PlanObjectCopy validates the transfer boundary and explains why the
// provider cannot execute a cross-Node copy yet. This is intentionally a plan,
// not a successful transfer: the source and target repository endpoints must
// be resolved by a Node-local authenticated route before restic copy can run.
func (s *Store) PlanObjectCopy(ctx context.Context, offer transportrole.SnapshotTransferOffer) (ObjectCopyPlan, error) {
	if err := offer.Validate(time.Now()); err != nil {
		return ObjectCopyPlan{}, errs.New(errs.InvalidInput, "snapshot_transfer_offer_invalid", "快照传输授权无效")
	}
	if offer.Provider != "restic" || offer.TransferMode != transportrole.TransferModeResticObjectCopy {
		return ObjectCopyPlan{}, errs.New(errs.Precondition, "restic_object_copy_mode_required", "restic 对象复制需要 restic_object_copy 模式")
	}
	if ctx != nil {
		select {
		case <-ctx.Done():
			return ObjectCopyPlan{}, errs.New(errs.Cancelled, "restic_transfer_cancelled", "快照传输已取消")
		default:
		}
	}
	return ObjectCopyPlan{
		Supported:  false,
		Reason:     "source_provider_endpoint_required",
		SourceNode: offer.Request.SourceNode,
		TargetNode: offer.Request.TargetNode,
	}, nil
}

// CopySnapshotObjects is the cross-Node provider seam. It refuses to claim
// success until Core supplies an authenticated provider endpoint and a
// WorkHandle. In particular, it never serializes encrypted packs or passwords
// into the transfer channel.
func (s *Store) CopySnapshotObjects(ctx context.Context, offer transportrole.SnapshotTransferOffer) (transportrole.SnapshotFetchReceipt, error) {
	if _, err := s.PlanObjectCopy(ctx, offer); err != nil {
		return transportrole.SnapshotFetchReceipt{}, err
	}
	return transportrole.SnapshotFetchReceipt{}, errs.New(errs.Unavailable, "restic_object_copy_source_provider_required", "跨节点 restic 对象复制需要来源节点的受控 provider 端点")
}

// CopySnapshotObjectsLocal is the safe same-process optimization. Both Store
// values remain inside one trusted process, and CopyFrom keeps repository
// passwords in each Store's SecretReader while recording normal Intent and
// Outcome state through WorkHandle.
func (s *Store) CopySnapshotObjectsLocal(ctx context.Context, offer transportrole.SnapshotTransferOffer, source *Store, w host.WorkHandle) (transportrole.SnapshotFetchReceipt, error) {
	if _, err := s.PlanObjectCopy(ctx, offer); err != nil {
		return transportrole.SnapshotFetchReceipt{}, err
	}
	if source == nil {
		return transportrole.SnapshotFetchReceipt{}, errs.New(errs.Precondition, "restic_source_required", "本地对象复制必须提供来源 restic 存放位置")
	}
	if w == nil {
		return transportrole.SnapshotFetchReceipt{}, workRequired()
	}
	info, err := s.CopyFrom(ctx, offer.Request.Workspace, offer.Request.Snapshot, source, w)
	if err != nil {
		return transportrole.SnapshotFetchReceipt{}, err
	}
	return transportrole.SnapshotFetchReceipt{
		TransferID: offer.TransferID, Workspace: offer.Request.Workspace,
		Snapshot: offer.Request.Snapshot, Revision: offer.Request.Revision,
		SourceNode: offer.Request.SourceNode, TargetNode: offer.Request.TargetNode,
		Provider: "restic", ArtifactRef: info.NativeID,
		SizeBytes: offer.SizeBytes, DigestSHA256: offer.DigestSHA256,
		FetchedAt: time.Now().UTC(),
	}, nil
}

// CopySnapshotObjectsWithEndpoint executes the provider stage after Core has
// validated a node-local endpoint and an object delta. The endpoint remains
// an opaque handle; the source Store is resolved by the local Node and keeps
// its repository path and SecretReader private. This method is intentionally
// usable only by the same-process/provider adapter seam until the peer data
// plane can resolve handles on the source Node.
func (s *Store) CopySnapshotObjectsWithEndpoint(ctx context.Context, offer transportrole.SnapshotTransferOffer, endpoint transportrole.ProviderEndpoint, missing transportrole.MissingObjectPlan, source *Store, w host.WorkHandle) (transportrole.SnapshotFetchReceipt, error) {
	if _, err := s.PlanObjectCopyWithEndpoint(ctx, offer, endpoint, missing); err != nil {
		return transportrole.SnapshotFetchReceipt{}, err
	}
	if source == nil {
		return transportrole.SnapshotFetchReceipt{}, errs.New(errs.Precondition, "restic_source_required", "provider 端点尚未解析为本地来源存放位置")
	}
	if w == nil {
		return transportrole.SnapshotFetchReceipt{}, workRequired()
	}
	info, err := s.CopyFrom(ctx, offer.Request.Workspace, offer.Request.Snapshot, source, w)
	if err != nil {
		return transportrole.SnapshotFetchReceipt{}, err
	}
	receipt := transportrole.SnapshotFetchReceipt{
		TransferID: offer.TransferID, Workspace: offer.Request.Workspace,
		Snapshot: offer.Request.Snapshot, Revision: offer.Request.Revision,
		SourceNode: offer.Request.SourceNode, TargetNode: offer.Request.TargetNode,
		Provider: "restic", ArtifactRef: info.NativeID,
		SizeBytes: offer.SizeBytes, DigestSHA256: offer.DigestSHA256,
		FetchedAt: time.Now().UTC(),
	}
	if err := receipt.ValidateFor(offer.Request); err != nil {
		return transportrole.SnapshotFetchReceipt{}, errs.New(errs.UnknownOutcome, "restic_copy_receipt_invalid", "restic 对象复制完成但回执无法核对")
	}
	return receipt, nil
}

var _ transportrole.ResticObjectCopyProvider = (*Store)(nil)

type transferArtifact struct {
	root, path string
	digest     archive.Digest
	created    time.Time
}

// 压缩包摘要只确认传输字节。入库前还要确认内容属于请求的快照版本。
func verifyTransferRevision(ctx context.Context, root, expected string) error {
	revision, err := snapshot.ContentRevision(ctx, root)
	if err != nil {
		return errs.Wrap(err, errs.Unavailable, "snapshot_transfer_revision_unavailable", "无法核对传输目录版本")
	}
	if revision != expected {
		return errs.New(errs.Conflict, "snapshot_transfer_revision_mismatch", "传输目录与登记的快照版本不一致")
	}
	return nil
}

// 暂存归档归属于产生它的 Store，同名项目不能互相消耗授权。
type transferCache struct {
	mu      sync.Mutex
	pending map[transportrole.SnapshotFetchRequest]*transferArtifact
}

const transferArtifactTTL = 30 * time.Minute

// 关闭仓库时传零值，清理尚未领取的全部归档。
func (c *transferCache) clear(now time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	var result error
	for key, artifact := range c.pending {
		if now.IsZero() || now.Sub(artifact.created) >= transferArtifactTTL {
			if err := os.RemoveAll(artifact.root); err != nil {
				result = errors.Join(result, err)
				continue
			}
			delete(c.pending, key)
		}
	}
	if result != nil {
		return errs.Wrap(result, errs.Unavailable, "transfer_cleanup_failed", "无法清理暂存归档")
	}
	return nil
}

type transferReadCloser struct {
	io.ReadCloser
	cleanup func()
	once    sync.Once
}

func (r *transferReadCloser) Close() error {
	err := r.ReadCloser.Close()
	r.once.Do(r.cleanup)
	return err
}

// VerifiedLocalTransfer 只核对本地不可变对象。缺失允许正常取件，已有对象冲突必须交给原任务对账。
func (s *Store) VerifiedLocalTransfer(ctx context.Context, in transportrole.SnapshotFetchRequest) (transportrole.SnapshotFetchReceipt, bool, error) {
	var empty transportrole.SnapshotFetchReceipt
	if err := in.Validate(); err != nil {
		return empty, false, err
	}
	repo, err := s.repository(in.Workspace)
	if err != nil || isRemoteRepository(repo.Path) {
		return empty, false, err
	}
	if _, err := os.Stat(filepath.Join(repo.Path, "config")); os.IsNotExist(err) {
		return empty, false, nil
	} else if err != nil {
		return empty, false, err
	}
	info, err := s.verifiedTransferSnapshot(ctx, in)
	if err != nil {
		if errs.Normalize(err).Reason == "snapshot_not_found" {
			return empty, false, nil
		}
		return empty, false, err
	}
	return transportrole.SnapshotFetchReceipt{Workspace: in.Workspace, Snapshot: in.Snapshot, Revision: in.Revision, SourceNode: in.SourceNode, TargetNode: in.TargetNode, Provider: "restic", ArtifactRef: info.NativeID, FetchedAt: time.Now().UTC()}, true, nil
}

func (s *Store) verifiedTransferSnapshot(ctx context.Context, in transportrole.SnapshotFetchRequest) (snapshot.SnapInfo, error) {
	info, err := s.Observe(ctx, in.Workspace, in.Snapshot)
	if err != nil {
		return snapshot.SnapInfo{}, err
	}
	root, err := os.MkdirTemp("", "unimi-restic-existing-")
	if err != nil {
		return snapshot.SnapInfo{}, err
	}
	defer os.RemoveAll(root)
	if err := s.RestoreNative(ctx, in.Workspace, info.NativeID, root); err != nil {
		return snapshot.SnapInfo{}, err
	}
	return info, verifyTransferRevision(ctx, root, in.Revision)
}
