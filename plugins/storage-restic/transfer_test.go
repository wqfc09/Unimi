package restic

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	transportrole "github.com/wqfc09/unimi/core/contract/roles/transport"
	"github.com/wqfc09/unimi/core/contract/roles/transport/archive"
)

func TestTransferArtifactExpiryCleansTemporaryDirectory(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(root+"/payload", []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	key := objectCopyOffer().Request
	cache := transferCache{pending: map[transportrole.SnapshotFetchRequest]*transferArtifact{key: {root: root, created: time.Now().Add(-transferArtifactTTL - time.Second)}}}
	if err := cache.clear(time.Now()); err != nil {
		t.Fatal(err)
	}
	_, present := cache.pending[key]
	if present {
		t.Fatal("过期传输产物仍在缓存")
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("过期传输目录未清理: %v", err)
	}
}

func objectCopyOffer() transportrole.SnapshotTransferOffer {
	return transportrole.SnapshotTransferOffer{
		TransferID: "tr_object-copy",
		Request: transportrole.SnapshotFetchRequest{
			Workspace: "ws_test", Snapshot: "S-0001", Revision: "r1",
			SourceNode: "node_source", TargetNode: "node_target",
		},
		TransferMode: transportrole.TransferModeResticObjectCopy,
		Provider:     "restic", SizeBytes: 1,
		DigestSHA256: "0000000000000000000000000000000000000000000000000000000000000000",
		ExpiresAt:    time.Now().Add(time.Minute),
	}
}

func TestObjectCopyPlanRequiresSourceProviderEndpoint(t *testing.T) {
	plan, err := (&Store{}).PlanObjectCopy(context.Background(), objectCopyOffer())
	if err != nil {
		t.Fatalf("PlanObjectCopy error: %v", err)
	}
	if plan.Supported || plan.Reason != "source_provider_endpoint_required" {
		t.Fatalf("unexpected object-copy plan: %+v", plan)
	}
}

func TestObjectCopyDoesNotClaimCrossNodeSuccess(t *testing.T) {
	_, err := (&Store{}).CopySnapshotObjects(context.Background(), objectCopyOffer())
	e := errs.Normalize(err)
	if e.Code != errs.Unavailable || e.Reason != "restic_object_copy_source_provider_required" {
		t.Fatalf("unexpected object-copy error: %v", err)
	}
}

// fixtureObjectCopyEndpoint is a controlled source-node seam. It represents
// the authenticated provider endpoint that a real Node will expose later; it
// deliberately carries only the logical offer and an opaque native reference,
// never a repository path, password, or encrypted pack bytes.
type fixtureObjectCopyEndpoint struct {
	calls int
}

func (e *fixtureObjectCopyEndpoint) CopySnapshotObjects(ctx context.Context, offer transportrole.SnapshotTransferOffer) (transportrole.SnapshotFetchReceipt, error) {
	if err := offer.Validate(time.Now()); err != nil {
		return transportrole.SnapshotFetchReceipt{}, err
	}
	if offer.Provider != "restic" || offer.TransferMode != transportrole.TransferModeResticObjectCopy {
		return transportrole.SnapshotFetchReceipt{}, errs.New(errs.Precondition, "fixture_object_copy_mode_required", "fixture endpoint 只接受 restic_object_copy")
	}
	select {
	case <-ctx.Done():
		return transportrole.SnapshotFetchReceipt{}, ctx.Err()
	default:
	}
	e.calls++
	return transportrole.SnapshotFetchReceipt{
		TransferID: offer.TransferID, Workspace: offer.Request.Workspace,
		Snapshot: offer.Request.Snapshot, Revision: offer.Request.Revision,
		SourceNode: offer.Request.SourceNode, TargetNode: offer.Request.TargetNode,
		Provider: "restic", ArtifactRef: "restic-native-fixture",
		SizeBytes: offer.SizeBytes, DigestSHA256: offer.DigestSHA256,
		FetchedAt: time.Now().UTC(),
	}, nil
}

func TestResticObjectCopyControlledSourceEndpointFixture(t *testing.T) {
	offer := objectCopyOffer()
	endpoint := &fixtureObjectCopyEndpoint{}
	// The production Store still fails closed until Core supplies this endpoint;
	// the fixture exercises the endpoint boundary without claiming VPS/GDrive.
	plan, err := (&Store{}).PlanObjectCopy(context.Background(), offer)
	if err != nil || plan.Reason != "source_provider_endpoint_required" {
		t.Fatalf("unexpected object-copy plan: %+v, %v", plan, err)
	}
	receipt, err := endpoint.CopySnapshotObjects(context.Background(), offer)
	if err != nil {
		t.Fatal(err)
	}
	if err := receipt.ValidateFor(offer.Request); err != nil {
		t.Fatalf("fixture receipt rejected: %v", err)
	}
	if endpoint.calls != 1 || receipt.ArtifactRef != "restic-native-fixture" {
		t.Fatalf("unexpected controlled endpoint result: calls=%d receipt=%+v", endpoint.calls, receipt)
	}
}

func TestPlanObjectCopyWithEndpointKeepsCredentialsOutOfContract(t *testing.T) {
	request := transportrole.SnapshotFetchRequest{Workspace: "ws_demo", Snapshot: "S-0001", Revision: "r1", SourceNode: "node_source", TargetNode: "node_target"}
	offer := transportrole.SnapshotTransferOffer{TransferID: "tr_demo", Request: request, Provider: "restic", TransferMode: transportrole.TransferModeResticObjectCopy, SizeBytes: 1, DigestSHA256: strings.Repeat("a", 64), ExpiresAt: time.Now().Add(time.Minute)}
	endpoint := transportrole.ProviderEndpoint{Node: "node_source", Provider: "restic", Route: "direct", Handle: "h_demo", ExpiresAt: time.Now().Add(time.Minute)}
	missing := transportrole.MissingObjectPlan{Provider: "restic", Snapshot: "S-0001", ChunkerParams: "chunker-1", ObjectIDs: []string{strings.Repeat("b", 64)}, EstimatedBytes: 32}
	plan, err := (&Store{}).PlanObjectCopyWithEndpoint(context.Background(), offer, endpoint, missing)
	if err != nil || !plan.Supported || plan.Endpoint == nil || plan.Missing == nil {
		t.Fatalf("plan=%+v err=%v", plan, err)
	}
}

func TestPlanObjectCopyWithEndpointRejectsExpiredOrMalformedPlan(t *testing.T) {
	request := transportrole.SnapshotFetchRequest{Workspace: "ws_demo", Snapshot: "S-0001", Revision: "r1", SourceNode: "node_source", TargetNode: "node_target"}
	offer := transportrole.SnapshotTransferOffer{TransferID: "tr_demo", Request: request, Provider: "restic", TransferMode: transportrole.TransferModeResticObjectCopy, SizeBytes: 1, DigestSHA256: strings.Repeat("a", 64), ExpiresAt: time.Now().Add(time.Minute)}
	endpoint := transportrole.ProviderEndpoint{Node: "node_source", Provider: "restic", Route: "direct", Handle: "h_demo", ExpiresAt: time.Now().Add(-time.Minute)}
	missing := transportrole.MissingObjectPlan{Provider: "restic", Snapshot: "S-0001", ChunkerParams: "chunker-1", ObjectIDs: []string{"../pack"}}
	if _, err := (&Store{}).PlanObjectCopyWithEndpoint(context.Background(), offer, endpoint, missing); err == nil {
		t.Fatal("expected endpoint validation error")
	}
}

func TestCopySnapshotObjectsWithEndpointRequiresLocalSourceResolution(t *testing.T) {
	offer := objectCopyOffer()
	endpoint := transportrole.ProviderEndpoint{Node: "node_source", Provider: "restic", Route: "direct", Handle: "h_demo", ExpiresAt: time.Now().Add(time.Minute)}
	missing := transportrole.MissingObjectPlan{Provider: "restic", Snapshot: "S-0001", ChunkerParams: "chunker-1", ObjectIDs: []string{strings.Repeat("b", 64)}, EstimatedBytes: 32}
	_, err := (&Store{}).CopySnapshotObjectsWithEndpoint(context.Background(), offer, endpoint, missing, nil, &testWork{})
	if e := errs.Normalize(err); e.Code != errs.Precondition || e.Reason != "restic_source_required" {
		t.Fatalf("unexpected unresolved endpoint error: %v", err)
	}
}

func TestTransferRejectsWrongContentBeforeBackup(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(root+"/payload", []byte("B"), 0600); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	digest, err := archive.CreateTarZstd(t.Context(), &buf, root)
	if err != nil {
		t.Fatal(err)
	}
	offer := objectCopyOffer()
	offer.TransferMode = transportrole.TransferModeArchiveStream
	offer.SizeBytes, offer.DigestSHA256 = digest.SizeBytes, digest.DigestSHA256
	work := &testWork{}
	_, err = (&Store{}).ImportTransferWithWork(t.Context(), offer, &buf, work)
	if err == nil || errs.Normalize(err).Reason != "snapshot_transfer_revision_mismatch" || len(work.intents) != 0 {
		t.Fatal("版本错误的归档进入了备份流程", err, work.intents)
	}
}
