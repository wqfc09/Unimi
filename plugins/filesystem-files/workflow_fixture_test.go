package files

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/roles/snapshot"
	"github.com/wqfc09/unimi/core/contract/roles/transport/archive"
)

// TestReplicaAgentWorkflowFixture keeps the cross-node acceptance boundary
// deterministic: presence chooses a source, archive_stream carries a logical
// Snapshot payload, and the existing materializer produces an opaque Replica
// receipt. It uses no real VPS, GDrive, credentials, or restic pack files.
func TestReplicaAgentWorkflowFixture(t *testing.T) {
	ctx := context.Background()
	workspace := "ws_fixture_" + strings.ToLower(ulid.Make().String())
	snapshotID := "S-0001"
	f := newCheckoutFixture(t)
	f.request.Workspace = workspace
	f.request.Snapshot = snapshotID
	revision := f.bindSnapshotRevision(t)
	now := time.Now().UTC()
	digest := "0000000000000000000000000000000000000000000000000000000000000000"
	presence := snapshot.Presence{
		Workspace: workspace, Snapshot: snapshotID, Revision: revision,
		Node: "node_source", Provider: "restic", ArtifactRef: "restic-native-fixture",
		SizeBytes: 1, DigestSHA256: digest, CreatedAt: now,
	}
	reconciled, err := snapshot.Reconcile(snapshot.ReconcileRequest{
		Workspace: workspace, Snapshot: snapshotID, WantRevision: presence.Revision,
		Now: now, Remote: []snapshot.PresenceObservation{{Presence: presence, ObservedAt: now, FreshUntil: now.Add(time.Minute), Verified: true}},
	})
	if err != nil || reconciled.Action != snapshot.ReconcileFetch || reconciled.Source == nil {
		t.Fatalf("presence did not select fetch: %+v, %v", reconciled, err)
	}

	// Model the transport seam with a tiny archive payload. The production
	// source endpoint supplies this stream; this fixture only checks digest and
	// extraction before handing the logical Snapshot to the Replica layer.
	sourceDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(sourceDir, "restored.txt"), []byte(snapshotID), 0600); err != nil {
		t.Fatal(err)
	}
	var wire bytes.Buffer
	d, err := archive.CreateTarZstd(ctx, &wire, sourceDir)
	if err != nil {
		t.Fatal(err)
	}
	targetDir := t.TempDir()
	if err := archive.ExtractTarZstd(ctx, bytes.NewReader(wire.Bytes()), targetDir, d); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(targetDir, "restored.txt")); err != nil || string(data) != snapshotID {
		t.Fatalf("fetched Snapshot payload not restored: %q, %v", data, err)
	}

	createReplicaCoreMirror(t, f.store.DB())
	work := &coordinatorWork{id: ids.WorkID("w_" + ulid.Make().String())}
	if _, err := f.manager.Checkout(ctx, f.request, work); err != nil {
		t.Fatal(err)
	}
	baseline, receipt, err := f.manager.PrepareReplica(ctx, workspace, snapshotID, f.request.Requester, f.request.ID, work)
	if err != nil {
		t.Fatal(err)
	}
	if baseline.Revision != presence.Revision || receipt.BaselineID != baseline.BaselineID || receipt.ReplicaID == "" || receipt.State != "materialized" {
		t.Fatalf("Snapshot→Replica workflow receipt incomplete: baseline=%+v receipt=%+v", baseline, receipt)
	}
	if _, err := os.Stat(filepath.Join(f.config.Root, receipt.ReplicaID, "restored.txt")); err != nil {
		t.Fatalf("Replica baseline was not materialized: %v", err)
	}
}
