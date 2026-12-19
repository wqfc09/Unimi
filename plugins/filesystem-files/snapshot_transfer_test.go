package files

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/ids"
	transportrole "github.com/wqfc09/unimi/core/contract/roles/transport"
)

type fakeSnapshotFetcher struct {
	receipt transportrole.SnapshotFetchReceipt
	err     error
	seen    []transportrole.SnapshotFetchRequest
}

func (f *fakeSnapshotFetcher) FetchSnapshot(_ context.Context, in transportrole.SnapshotFetchRequest) (transportrole.SnapshotFetchReceipt, error) {
	f.seen = append(f.seen, in)
	if f.err != nil {
		return transportrole.SnapshotFetchReceipt{}, f.err
	}
	return f.receipt, nil
}

func TestFetchSnapshotForStorageRequiresExplicitFetcher(t *testing.T) {
	f := newCheckoutFixture(t)
	_, err := f.manager.FetchSnapshotForStorage(context.Background(), transportrole.SnapshotFetchRequest{Workspace: f.request.Workspace, Snapshot: f.request.Snapshot, Revision: "rev-1", SourceNode: "node_source", TargetNode: "node_target"})
	if failure := requireCode(t, err, errs.Unavailable); failure.Reason != "cross_node_snapshot_transfer_unavailable" {
		t.Fatalf("unexpected unavailable reason: %q", failure.Reason)
	}
}

func TestFetchSnapshotForStorageChecksContextBeforeFetcher(t *testing.T) {
	f := newCheckoutFixture(t)
	req := transportrole.SnapshotFetchRequest{Workspace: f.request.Workspace, Snapshot: f.request.Snapshot, Revision: "rev-1", SourceNode: "node_source", TargetNode: "node_target"}
	fetcher := &fakeSnapshotFetcher{receipt: transportrole.SnapshotFetchReceipt{Workspace: req.Workspace, Snapshot: req.Snapshot, Revision: req.Revision, SourceNode: req.SourceNode, TargetNode: req.TargetNode, Provider: "fixture", ArtifactRef: "artifact_1", FetchedAt: time.Now().UTC()}}
	if err := f.manager.BindSnapshotFetcher(fetcher); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := f.manager.FetchSnapshotForStorage(ctx, req)
	requireCode(t, err, errs.Cancelled)
	if err == nil {
		t.Fatal("cancelled fetch unexpectedly succeeded")
	}
	if len(fetcher.seen) != 0 {
		t.Fatalf("fetcher was called after cancellation: %d calls", len(fetcher.seen))
	}
}

func TestFetchSnapshotForStorageValidatesReceiptAndTarget(t *testing.T) {
	f := newCheckoutFixture(t)
	f.manager.node = "node_target"
	req := transportrole.SnapshotFetchRequest{Workspace: f.request.Workspace, Snapshot: f.request.Snapshot, Revision: "rev-1", SourceNode: "node_source", TargetNode: "node_target"}
	fetcher := &fakeSnapshotFetcher{receipt: transportrole.SnapshotFetchReceipt{Workspace: req.Workspace, Snapshot: req.Snapshot, Revision: req.Revision, SourceNode: req.SourceNode, TargetNode: req.TargetNode, Provider: "fixture", ArtifactRef: "artifact_1", FetchedAt: time.Now().UTC()}}
	if err := f.manager.BindSnapshotFetcher(fetcher); err != nil {
		t.Fatal(err)
	}
	if _, err := f.manager.FetchSnapshotForStorage(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if len(fetcher.seen) != 1 || fetcher.seen[0] != req {
		t.Fatalf("fetcher saw %+v, want %+v", fetcher.seen, req)
	}
	fetcher.receipt.Revision = "stale"
	if _, err := f.manager.FetchSnapshotForStorage(context.Background(), req); requireCode(t, err, errs.Conflict).Reason != "snapshot_fetch_receipt_invalid" {
		t.Fatal(err)
	}
	if _, err := f.manager.FetchSnapshotForStorage(context.Background(), transportrole.SnapshotFetchRequest{Workspace: req.Workspace, Snapshot: req.Snapshot, Revision: req.Revision, SourceNode: req.SourceNode, TargetNode: "node_other"}); requireCode(t, err, errs.Precondition).Reason != "snapshot_fetch_target_mismatch" {
		t.Fatal(err)
	}
}

func TestPrepareReplicaOnStorageFetchesAndReusesLocalMaterializer(t *testing.T) {
	f := newCheckoutFixture(t)
	createReplicaCoreMirror(t, f.store.DB())
	f.manager.node = "node_target"
	revision := f.bindSnapshotRevision(t)
	f.manager.sourceRevision = func(context.Context, string) (string, error) {
		t.Fatal("remote preparation read the live workspace")
		return "", nil
	}
	req := transportrole.SnapshotFetchRequest{Workspace: f.request.Workspace, Snapshot: f.request.Snapshot, Revision: revision, SourceNode: "node_source", TargetNode: "node_target"}
	fetcher := &fakeSnapshotFetcher{receipt: transportrole.SnapshotFetchReceipt{Workspace: req.Workspace, Snapshot: req.Snapshot, Revision: req.Revision, SourceNode: req.SourceNode, TargetNode: req.TargetNode, Provider: "fixture", ArtifactRef: "artifact_1", FetchedAt: time.Now().UTC()}}
	if err := f.manager.BindSnapshotFetcher(fetcher); err != nil {
		t.Fatal(err)
	}
	owner := string(ids.NewThread())
	checkoutID := "co_" + ulid.Make().String()
	request := ReplicaPreparationRequest{Workspace: f.request.Workspace, Snapshot: f.request.Snapshot, Revision: revision, SourceNode: "node_source", TargetNode: "node_target", Owner: owner, CheckoutID: checkoutID}
	baseline, receipt, err := f.manager.PrepareReplicaOnStorage(context.Background(), request, &coordinatorWork{id: "wrk_remote_fixture"})
	if err != nil {
		t.Fatal(err)
	}
	if baseline.BaselineID == "" || receipt.ReplicaID == "" || receipt.Owner != owner || len(fetcher.seen) != 1 {
		t.Fatalf("unexpected remote preparation: baseline=%+v receipt=%+v fetches=%d", baseline, receipt, len(fetcher.seen))
	}
	again, retry, err := f.manager.PrepareReplicaOnStorage(context.Background(), request, &coordinatorWork{id: "wrk_remote_retry"})
	if err != nil || again.BaselineID != baseline.BaselineID || retry != receipt || len(fetcher.seen) != 1 || f.snapshots.restores != 2 {
		t.Fatalf("remote retry did not reuse the old replica: baseline=%+v receipt=%+v fetches=%d restores=%d err=%v", again, retry, len(fetcher.seen), f.snapshots.restores, err)
	}
}

func TestPrepareReplicaOnStorageChecksRevisionBeforeFetch(t *testing.T) {
	f := newCheckoutFixture(t)
	f.bindSnapshotRevision(t)
	fetcher := &fakeSnapshotFetcher{}
	if err := f.manager.BindSnapshotFetcher(fetcher); err != nil {
		t.Fatal(err)
	}
	_, _, err := f.manager.PrepareReplicaOnStorage(context.Background(), ReplicaPreparationRequest{Workspace: f.request.Workspace, Snapshot: f.request.Snapshot, Revision: "rev-stale", SourceNode: "node_source", TargetNode: "node_target", Owner: f.request.Requester, CheckoutID: f.request.ID}, &coordinatorWork{id: "wrk_stale_remote"})
	if requireCode(t, err, errs.Conflict).Reason != "replica_source_changed" {
		t.Fatal(err)
	}
	if len(fetcher.seen) != 0 {
		t.Fatal("stale revision was transferred")
	}
}

func TestBindSnapshotFetcherRejectsDuplicateAndNil(t *testing.T) {
	f := newCheckoutFixture(t)
	if requireCode(t, f.manager.BindSnapshotFetcher(nil), errs.InvalidInput).Reason != "snapshot_fetcher_required" {
		t.Fatal("nil fetcher was accepted")
	}
	fetcher := &fakeSnapshotFetcher{err: errors.New("offline")}
	if err := f.manager.BindSnapshotFetcher(fetcher); err != nil {
		t.Fatal(err)
	}
	if requireCode(t, f.manager.BindSnapshotFetcher(fetcher), errs.Conflict).Reason != "snapshot_fetcher_exists" {
		t.Fatal("duplicate fetcher was accepted")
	}
}
