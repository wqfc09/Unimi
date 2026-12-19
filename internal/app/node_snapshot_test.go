package app

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	transportrole "github.com/wqfc09/unimi/core/contract/roles/transport"
	"github.com/wqfc09/unimi/core/core/authz"
)

type snapshotProducerFixture struct {
	invalid bool
	calls   int
}

func (f *snapshotProducerFixture) FetchSnapshot(_ context.Context, in transportrole.SnapshotFetchRequest) (transportrole.SnapshotFetchReceipt, error) {
	f.calls++
	receipt := transportrole.SnapshotFetchReceipt{
		Workspace: in.Workspace, Snapshot: in.Snapshot, Revision: in.Revision,
		SourceNode: in.SourceNode, TargetNode: in.TargetNode,
		Provider: "fixture", ArtifactRef: "artifact_1", FetchedAt: time.Now().UTC(),
	}
	if f.invalid {
		receipt.Revision = "stale"
	}
	return receipt, nil
}

type snapshotResourceReader struct {
	workspace host.WorkspaceData
	snapshot  host.SnapshotData
}

type deniedSnapshotResourceReader struct{}

func (deniedSnapshotResourceReader) Get(context.Context, host.ResourceRef) (host.Resource, error) {
	return host.Resource{}, errs.New(errs.PermissionDenied, "delegation_action_denied", "source read permission required")
}

func (r snapshotResourceReader) Get(_ context.Context, ref host.ResourceRef) (host.Resource, error) {
	data := host.Resource{ID: ref.ID, Kind: ref.Kind, Node: "node_source"}
	if ref.Kind == "workspace" {
		encoded, _ := json.Marshal(r.workspace)
		data.Data = encoded
		return data, nil
	}
	encoded, _ := json.Marshal(r.snapshot)
	data.Data = encoded
	return data, nil
}

func TestSnapshotFetchDefinitionRequiresExplicitProducer(t *testing.T) {
	request := transportrole.SnapshotFetchRequest{Workspace: "ws_demo", Snapshot: "S-0001", Revision: "rev-1", SourceNode: "node_source", TargetNode: "node_target"}
	ctx := authz.WithPrincipal(context.Background(), authz.Principal{ID: "prn_test", ViaNode: "node_target"})
	resources := snapshotResourceReader{
		workspace: host.WorkspaceData{LatestSnapshot: stringPtr("S-0002"), LiveRevision: stringPtr("rev-current")},
		snapshot:  host.SnapshotData{Workspace: "ws_demo", SourceRevision: stringPtr("rev-1")},
	}

	without := snapshotFetchDefinition("node_source", nil, nil)
	if _, err := without.Handler(ctx, request, nil); errs.Normalize(err).Reason != "cross_node_snapshot_transfer_unavailable" {
		t.Fatalf("missing producer reason: %v", err)
	}

	with := snapshotFetchDefinition("node_source", resources, &snapshotProducerFixture{})
	data, err := with.Handler(ctx, request, nil)
	if err != nil {
		t.Fatal(err)
	}
	receipt, ok := data.(transportrole.SnapshotFetchReceipt)
	if !ok || receipt.Provider != "fixture" || receipt.ArtifactRef != "artifact_1" {
		t.Fatalf("unexpected receipt: %#v", data)
	}
}

func TestSnapshotFetchDefinitionBindsAuthenticatedPeer(t *testing.T) {
	request := transportrole.SnapshotFetchRequest{Workspace: "ws_demo", Snapshot: "S-0001", Revision: "rev-1", SourceNode: "node_other", TargetNode: "node_target"}
	ctx := authz.WithPrincipal(context.Background(), authz.Principal{ID: "prn_test", ViaNode: "node_target"})
	definition := snapshotFetchDefinition("node_source", nil, &snapshotProducerFixture{})
	if _, err := definition.Handler(ctx, request, nil); errs.Normalize(err).Reason != "snapshot_fetch_peer_mismatch" {
		t.Fatalf("peer mismatch reason: %v", err)
	}
}

func TestSnapshotFetchDefinitionRejectsInvalidReceiptAsUnknown(t *testing.T) {
	request := transportrole.SnapshotFetchRequest{Workspace: "ws_demo", Snapshot: "S-0001", Revision: "rev-1", SourceNode: "node_source", TargetNode: "node_target"}
	ctx := authz.WithPrincipal(context.Background(), authz.Principal{ID: "prn_test", ViaNode: "node_target"})
	producer := &snapshotProducerFixture{invalid: true}
	resources := snapshotResourceReader{
		workspace: host.WorkspaceData{LatestSnapshot: stringPtr("S-0001"), LiveRevision: stringPtr("rev-1")},
		snapshot:  host.SnapshotData{Workspace: "ws_demo", SourceRevision: stringPtr("rev-1")},
	}
	definition := snapshotFetchDefinition("node_source", resources, producer)
	_, err := definition.Handler(ctx, request, nil)
	failure := errs.Normalize(err)
	if failure == nil || failure.Code != errs.UnknownOutcome || failure.SideEffect != errs.SideEffectPossible || producer.calls != 1 {
		t.Fatalf("invalid producer receipt: %+v calls=%d", failure, producer.calls)
	}
}

func TestSnapshotFetchDefinitionPrevalidatesSourceBeforeProducer(t *testing.T) {
	request := transportrole.SnapshotFetchRequest{Workspace: "ws_demo", Snapshot: "S-0001", Revision: "rev-1", SourceNode: "node_source", TargetNode: "node_target"}
	ctx := authz.WithPrincipal(context.Background(), authz.Principal{ID: "prn_test", ViaNode: "node_target"})
	producer := &snapshotProducerFixture{}
	resources := snapshotResourceReader{
		workspace: host.WorkspaceData{LatestSnapshot: stringPtr("S-0001"), LiveRevision: stringPtr("rev-1")},
		snapshot:  host.SnapshotData{Workspace: "ws_demo", SourceRevision: stringPtr("rev-recorded")},
	}
	definition := snapshotFetchDefinition("node_source", resources, producer)
	_, err := definition.Handler(ctx, request, nil)
	failure := errs.Normalize(err)
	if failure == nil || failure.Code != errs.Conflict || failure.Reason != "snapshot_fetch_revision_mismatch" || producer.calls != 0 {
		t.Fatalf("stale source reached producer: %+v calls=%d", failure, producer.calls)
	}
}

func TestSnapshotFetchDefinitionRejectsSnapshotWithoutRecordedRevision(t *testing.T) {
	request := transportrole.SnapshotFetchRequest{Workspace: "ws_demo", Snapshot: "S-0001", Revision: "rev-1", SourceNode: "node_source", TargetNode: "node_target"}
	ctx := authz.WithPrincipal(context.Background(), authz.Principal{ID: "prn_test", ViaNode: "node_target"})
	producer := &snapshotProducerFixture{}
	resources := snapshotResourceReader{
		workspace: host.WorkspaceData{LatestSnapshot: stringPtr("S-0001"), LiveRevision: stringPtr("rev-1")},
		snapshot:  host.SnapshotData{Workspace: "ws_demo"},
	}
	definition := snapshotFetchDefinition("node_source", resources, producer)
	_, err := definition.Handler(ctx, request, nil)
	failure := errs.Normalize(err)
	if failure == nil || failure.Code != errs.Conflict || failure.Reason != "snapshot_fetch_revision_mismatch" || producer.calls != 0 {
		t.Fatalf("snapshot without recorded revision reached producer: %+v calls=%d", failure, producer.calls)
	}
}

func TestSnapshotFetchDefinitionPreservesSourceReadDenial(t *testing.T) {
	request := transportrole.SnapshotFetchRequest{Workspace: "ws_demo", Snapshot: "S-0001", Revision: "rev-1", SourceNode: "node_source", TargetNode: "node_target"}
	ctx := authz.WithPrincipal(context.Background(), authz.Principal{ID: "prn_test", ViaNode: "node_target"})
	producer := &snapshotProducerFixture{}
	definition := snapshotFetchDefinition("node_source", deniedSnapshotResourceReader{}, producer)
	_, err := definition.Handler(ctx, request, nil)
	failure := errs.Normalize(err)
	if failure == nil || failure.Code != errs.PermissionDenied || producer.calls != 0 {
		t.Fatalf("source read denial was bypassed: %+v calls=%d", failure, producer.calls)
	}
}

func stringPtr(value string) *string { return &value }
