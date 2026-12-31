//go:build darwin || linux

package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/roles/replica"
	"github.com/wqfc09/unimi/core/contract/roles/transport"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/resource"
	files "github.com/wqfc09/unimi/plugins/filesystem-files"
	"github.com/wqfc09/unimi/plugins/storage-restic"
	"github.com/wqfc09/unimi/unimifs/sshfs"
)

// 同一条正式创建路径写入本机仓库及 rclone 后端，恢复时只交给远端提供方。
func TestReplicaRcloneStore(t *testing.T) {
	binary := os.Getenv("UNIMI_RCLONE_BINARY")
	if binary == "" || os.Getenv("UNIMI_RESTIC_BINARY") == "" {
		t.Skip("须提供真实 restic 和 rclone")
	}
	addr := unusedLoopbackAddress(t)
	var config []byte
	if dir, folder := os.Getenv("UNIMI_ACCEPTANCE_DRIVE_DIR"), os.Getenv("UNIMI_ACCEPTANCE_DRIVE_FOLDER"); dir != "" || folder != "" {
		config = driveAcceptanceConfig(t, dir, folder)
	} else {
		config = remoteCheckoutRcloneConfig(t, t.TempDir())
	}
	server := startRemoteCheckoutRclone(t, t.Context(), binary, addr, t.TempDir(), config)
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := server.Close(ctx); err != nil {
			t.Error(err)
		}
	}()
	f := newHistoricalReplicaFixture(t, "rest:http://"+addr+"/")
	closeCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := server.Close(closeCtx); err != nil {
		t.Fatal(err)
	}
	server = startRemoteCheckoutRclone(t, t.Context(), binary, addr, t.TempDir(), config)
	var verified int
	if err := f.scope.state.DB().QueryRow(`SELECT count(*) FROM res_snapshot_location l
 WHERE l.workspace=? AND l.location=? AND l.state='verified'
 AND EXISTS (SELECT 1 FROM work_attempt a WHERE a.kind='restic.copy' AND a.state='succeeded'
 AND json_extract(a.intent,'$.workspace')=l.workspace AND json_extract(a.intent,'$.snapshot')=l.snapshot
 AND json_extract(a.intent,'$.location')=l.location)`, f.workspace.ID, remoteCheckoutLocation).Scan(&verified); err != nil || verified != 2 {
		t.Fatal("远端已验证版本数", verified, err)
	}
	late := testPrepareReplicaHistoricalIsolation(t, f)
	t.Run("second_storage", func(t *testing.T) { testReplicaStorageTransfer(t, f, late) })
	ctx := ownerContext(late.Replica.Owner)
	d := ReplicaDirectory{Checkout: f.checkout, Replica: late.Replica.ReplicaID, Baseline: late.Baseline.BaselineID}
	if _, err := d.List(ownerContext(string(ids.NewThread())), "."); err == nil || errs.Normalize(err).Reason != "replica_owner_required" {
		t.Fatal("跨实例访问未按归属拒绝", err)
	}
	data, eof, err := d.ReadRange(ctx, "payload.txt", 0, 1024)
	if err != nil || !eof || !bytes.Equal(data, f.payloadA) {
		t.Fatal("历史副本普通目录读取失败", err)
	}
	old, err := d.OpenReader(ctx, "payload.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer old.(io.Closer).Close()
	if _, err := old.ReadAt(data[:1], 0); err != nil {
		t.Fatal(err)
	}
	var mount *sshfs.Handle
	if *sshfsBinary != "" {
		point := t.TempDir()
		mount = d.Mount(ctx, *sshfsBinary, point)
		defer func() {
			stop, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = mount.Unmount(stop)
		}()
		start, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		if err := mount.WaitReady(start); err != nil {
			t.Fatal(err)
		}
		t.Log(mount.Status())
		assertHistoricalPayload(t, filepath.Join(point, "payload.txt"), f.payloadA)
		if err := os.WriteFile(filepath.Join(point, "bad"), nil, 0600); !errors.Is(err, syscall.EROFS) {
			t.Fatal("未验证只读", err)
		}
	}
	if _, err := f.checkout.ReleaseReplica(ctx, replica.ReleaseInput{Owner: late.Replica.Owner, ReplicaID: d.Replica, ExpectedBaseline: d.Baseline, Disposition: "discard"}); err != nil {
		t.Fatal(err)
	}
	if _, err := old.ReadAt(data[:1], 0); err == nil {
		t.Fatal("租约释放后旧句柄仍可读")
	}
	if mount != nil {
		if err := mount.Wait(); err == nil {
			t.Fatal("未报告副本失效")
		}
		t.Log(mount.Status())
	}
}

// 两套节点数据库和独立密码，测试进程显式连接两个提供方，不模拟节点配对或授权。
func testReplicaStorageTransfer(t *testing.T, f historicalReplicaFixture, first historicalReplicaRun) {
	const node = "node_storage"
	target := newNodeScopeFixture(t, node)
	ws := f.workspace.ID
	dst, err := restic.New(restic.Config{Binary: os.Getenv("UNIMI_RESTIC_BINARY"), Location: "local-storage", Access: "direct", Repositories: map[string]restic.Repository{ws: {Path: filepath.Join(t.TempDir(), "repo"), PasswordRef: historicalReplicaPasswordRef}}}, historicalReplicaSecrets{historicalReplicaPasswordRef: []byte(rand.Text())})
	if err != nil {
		t.Fatal(err)
	}
	reader := resource.NewReader(f.scope.resources, authz.LocalPolicy{})
	root, err := os.MkdirTemp(t.TempDir(), "private")
	if err != nil {
		t.Fatal(err)
	}
	checkout, err := files.NewCheckoutManager(f.ctx, checkoutStore{state: target.state}, dst, reader, files.CheckoutConfig{Root: root, SourceRoots: []string{target.root}, Node: node})
	if err != nil {
		t.Fatal(err)
	}
	owner := string(ids.NewThread())
	request := files.ReplicaPreparationRequest{Workspace: ws, Snapshot: f.snapshotA, Revision: f.revisionA, SourceNode: "node_test", TargetNode: node, Owner: owner, CheckoutID: "co_" + ulid.Make().String()}
	var baseline replica.BaselineReceipt
	var receipt replica.ReplicaReceipt
	result, _ := runHistoricalWork(t, historicalReplicaFixture{scope: target}, ownerContext(owner), "storage.replica", ws, func(ctx context.Context, w host.WorkHandle) (any, error) {
		if err := checkout.BindSnapshotFetcher(acceptanceArchive{f.sourceStore, dst, w}); err != nil {
			return nil, err
		}
		var err error
		baseline, receipt, err = checkout.PrepareReplicaOnStorage(ctx, request, w)
		return receipt, err
	})
	if result.Err != nil {
		t.Fatal(result.Err)
	}
	if baseline.BaselineID == first.Baseline.BaselineID || baseline.ManifestRef == first.Baseline.ManifestRef || baseline.Revision != first.Baseline.Revision || receipt.LeaseID == first.Replica.LeaseID {
		t.Fatal("第二节点的基线、清单或租约未独立")
	}
	view := ReplicaDirectory{checkout, receipt.ReplicaID, baseline.BaselineID}
	data, eof, err := view.ReadRange(ownerContext(owner), "payload.txt", 0, 1024)
	if err != nil || !eof || !bytes.Equal(data, f.payloadA) {
		t.Fatal("第二节点副本字节不符", err)
	}
	if _, err := checkout.ReplicaWorkdir(ownerContext(owner), receipt.ReplicaID, owner, first.Baseline.BaselineID); err == nil {
		t.Fatal("接受了其他节点的基线编号")
	}
}

type acceptanceArchive struct {
	src, dst *restic.Store
	work     host.WorkHandle
}

func (a acceptanceArchive) FetchSnapshot(ctx context.Context, request transport.SnapshotFetchRequest) (transport.SnapshotFetchReceipt, error) {
	var empty transport.SnapshotFetchReceipt
	desc, err := a.src.DescribeTransfer(ctx, request)
	if err != nil {
		return empty, err
	}
	coordinator := transport.NewSnapshotTransferCoordinator()
	now := time.Now()
	offer, err := coordinator.IssueOffer("tr_"+ulid.Make().String(), request, desc, now.Add(time.Minute), now)
	if err != nil {
		return empty, err
	}
	if err := coordinator.Start(offer.TransferID, time.Now()); err != nil {
		return empty, err
	}
	if wrong, err := a.dst.OpenTransfer(ctx, offer); err == nil {
		wrong.Close()
		return empty, errors.New("其他仓库能领取来源归档")
	}
	stream, err := a.src.OpenTransfer(ctx, offer)
	if err != nil {
		return empty, err
	}
	defer stream.Close()
	receipt, err := a.dst.ImportTransferWithWork(ctx, offer, stream, a.work)
	if err != nil {
		return empty, err
	}
	return receipt, coordinator.Complete(offer.TransferID, receipt)
}
