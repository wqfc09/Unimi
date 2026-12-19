package files

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/wqfc09/unimi/core/contract/base"
	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/roles/replica"
)

func TestCoordinatorRestoresHistoricalReplicaWithoutLiveSource(t *testing.T) {
	f := newCheckoutFixture(t)
	createReplicaCoreMirror(t, f.store.DB())
	revision := f.bindSnapshotRevision(t)
	if err := os.Rename(f.config.SourceRoots[0], filepath.Join(t.TempDir(), "isolated")); err != nil {
		t.Fatal(err)
	}
	f.manager.sourceRevision = func(context.Context, string) (string, error) {
		t.Fatal("historical checkout and materialization consulted the live source")
		return "", nil
	}
	w := &coordinatorWork{id: "wrk_coordinator"}
	copy, err := f.manager.Checkout(context.Background(), f.request, w)
	if err != nil {
		t.Fatal(err)
	}
	if copy.BaseSourceRevision == nil || *copy.BaseSourceRevision != revision {
		t.Fatalf("checkout lost the snapshot revision: %+v", copy)
	}
	baseline, receipt, err := f.manager.PrepareReplica(context.Background(), f.request.Workspace, f.request.Snapshot, f.request.Requester, f.request.ID, w)
	if err != nil {
		t.Fatal(err)
	}
	if baseline.BaselineID == "" || baseline.Revision != revision || receipt.ReplicaID == "" || receipt.BaselineID != baseline.BaselineID || receipt.Owner != f.request.Requester || receipt.LeaseID == "" {
		t.Fatalf("Coordinator 本机 Replica 回执不完整: baseline=%+v receipt=%+v", baseline, receipt)
	}
	var bound string
	if err := f.store.DB().QueryRow(`SELECT coalesce(replica_id,'') FROM p_filesystem_checkout WHERE id=?`, f.request.ID).Scan(&bound); err != nil || bound != receipt.ReplicaID {
		t.Fatalf("checkout 未绑定 Replica: %q %v", bound, err)
	}
	workdir, err := f.manager.ReplicaWorkdir(context.Background(), receipt.ReplicaID, receipt.Owner, receipt.BaselineID)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(workdir, "restored.txt"))
	if err != nil || string(data) != f.request.Snapshot {
		t.Fatalf("Compute workdir 未使用独立 Replica: %q %v", data, err)
	}
	if err := os.WriteFile(filepath.Join(workdir, "restored.txt"), []byte("replica change"), 0600); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(copy.Path, "restored.txt")); err != nil || string(data) != f.request.Snapshot {
		t.Fatalf("replica edit changed the checkout: %q %v", data, err)
	}
	again, retry, err := f.manager.PrepareReplica(context.Background(), f.request.Workspace, f.request.Snapshot, f.request.Requester, f.request.ID, &coordinatorWork{id: "wrk_lookup"})
	if err != nil || again.BaselineID != baseline.BaselineID || retry != receipt || f.snapshots.restores != 2 {
		t.Fatalf("repeat preparation changed the existing replica: %+v %+v %v", again, retry, err)
	}
	if data, err := os.ReadFile(filepath.Join(workdir, "restored.txt")); err != nil || string(data) != "replica change" {
		t.Fatalf("repeat preparation erased the replica edit: %q %v", data, err)
	}
	var originalWork string
	if err := f.store.DB().QueryRow(`SELECT work_ref FROM p_filesystem_replica WHERE id=?`, receipt.ReplicaID).Scan(&originalWork); err != nil || originalWork != string(w.ID()) {
		t.Fatalf("repeat preparation changed the owner Work: %q %v", originalWork, err)
	}
}

func TestCoordinatorPrepareReplicaReusesBaselineAfterRestoreFailure(t *testing.T) {
	f := newCheckoutFixture(t)
	createReplicaCoreMirror(t, f.store.DB())
	f.bindSnapshotRevision(t)
	ownerA := f.request.Requester
	wA := &coordinatorWork{id: "wrk_restore_failure_a"}
	if _, err := f.manager.Checkout(context.Background(), f.request, wA); err != nil {
		t.Fatal(err)
	}
	// The checkout has already restored successfully. Fail only the subsequent
	// Replica restore so its unknown row cannot hide the shared Baseline.
	f.snapshots.restoreErr = errors.New("Replica restore failed")
	baseA, _, err := f.manager.PrepareReplica(context.Background(), f.request.Workspace, f.request.Snapshot, ownerA, f.request.ID, wA)
	if err == nil {
		t.Fatal("Replica restore unexpectedly succeeded")
	}
	if baseA.BaselineID == "" {
		t.Fatalf("failed materialization did not leave a reusable Baseline: %v", err)
	}

	ownerB := string(ids.NewThread())
	requestB := CheckoutRequest{ID: "co_" + ulid.Make().String(), Workspace: f.request.Workspace, Snapshot: f.request.Snapshot, Requester: ownerB}
	wB := &coordinatorWork{id: "wrk_restore_failure_b"}
	f.snapshots.restoreErr = nil
	f.manager.resources = checkoutResources{snapshotRevision: &baseA.Revision, workspaceVersion: baseA.ResourceVersion + 1}
	if _, err := f.manager.Checkout(context.Background(), requestB, wB); err != nil {
		t.Fatal(err)
	}
	baseB, receiptB, err := f.manager.PrepareReplica(context.Background(), requestB.Workspace, requestB.Snapshot, ownerB, requestB.ID, wB)
	if err != nil {
		t.Fatalf("new owner could not reuse Baseline after failed restore: %v", err)
	}
	if baseB.BaselineID != baseA.BaselineID || receiptB.Owner != ownerB {
		t.Fatalf("unexpected fan-out receipts: failed=%+v retry=%+v", baseA, receiptB)
	}
}

func TestMaterializeRejectsWrongSnapshotContent(t *testing.T) {
	f := newCheckoutFixture(t)
	ctx := context.Background()
	revision := f.bindSnapshotRevision(t)
	w := &coordinatorWork{id: "wrk_wrong_revision"}
	if _, err := f.manager.Checkout(ctx, f.request, w); err != nil {
		t.Fatal(err)
	}
	f.snapshots.restoreID = "S-0002"
	baseline, receipt, err := f.manager.PrepareReplica(ctx, f.request.Workspace, f.request.Snapshot, f.request.Requester, f.request.ID, w)
	if requireCode(t, err, errs.UnknownOutcome).Reason != "snapshot_restore_revision_mismatch" || baseline.Revision != revision || receipt.State != "unknown" {
		t.Fatalf("wrong restore did not fail closed: %+v %+v %v", baseline, receipt, err)
	}
	if found, err := f.manager.ReplicaBindingForCheckout(ctx, f.request.ID); requireCode(t, err, errs.UnknownOutcome).Reason != "replica_state_unknown" || found.ReplicaID != receipt.ReplicaID || found.State != "unknown" {
		t.Fatalf("wrong restore failed to leave a recovery binding: %+v %v", found, err)
	}
	f.snapshots.restoreID = ""
	_, retry, err := f.manager.PrepareReplica(ctx, f.request.Workspace, f.request.Snapshot, f.request.Requester, f.request.ID, &coordinatorWork{id: "wrk_reconcile_wrong_revision"})
	if requireCode(t, err, errs.UnknownOutcome).Reason != "replica_state_unknown" || retry.ReplicaID != receipt.ReplicaID || retry.LeaseID != receipt.LeaseID || f.snapshots.restores != 2 {
		t.Fatalf("retry started a new restore instead of preserving the original claim: %+v %v", retry, err)
	}
}

func TestLegacyReplicaIsNotReusedWithoutRestoreProof(t *testing.T) {
	f := newCheckoutFixture(t)
	ctx := context.Background()
	createReplicaCoreMirror(t, f.store.DB())
	f.bindSnapshotRevision(t)
	w := &coordinatorWork{id: "wrk_legacy_replica"}
	if _, err := f.manager.Checkout(ctx, f.request, w); err != nil {
		t.Fatal(err)
	}
	baseline, receipt, err := f.manager.PrepareReplica(ctx, f.request.Workspace, f.request.Snapshot, f.request.Requester, f.request.ID, w)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().Exec(`UPDATE p_filesystem_replica SET verified_source_revision=NULL WHERE id=?`, receipt.ReplicaID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.manager.ReplicaBindingForCheckout(ctx, f.request.ID); requireCode(t, err, errs.Conflict).Reason != "replica_snapshot_unverified" {
		t.Fatal(err)
	}
	if _, err := f.manager.ReplicaWorkdir(ctx, receipt.ReplicaID, receipt.Owner, receipt.BaselineID); requireCode(t, err, errs.Conflict).Reason != "replica_snapshot_unverified" {
		t.Fatal(err)
	}
	newID := "rep_" + ulid.Make().String()
	if _, err := f.manager.Materializer().Materialize(ctx, replica.MaterializeInput{BaselineID: baseline.BaselineID, ReplicaID: newID, Owner: string(ids.NewThread())}); err != nil {
		t.Fatalf("the shared baseline blocked a newly verified restore: %v", err)
	}
}

func TestMaterializeFailurePreservesOpaqueBinding(t *testing.T) {
	f := newCheckoutFixture(t)
	createReplicaCoreMirror(t, f.store.DB())
	revision := f.bindSnapshotRevision(t)
	base, err := f.manager.Materializer().Baseline(context.Background(), replica.BaselineInput{Workspace: f.request.Workspace, Source: f.request.Snapshot, Revision: revision, Owner: f.request.Requester})
	if err != nil {
		t.Fatal(err)
	}
	f.snapshots.restoreErr = errors.New("restore unavailable")
	id := "rep_" + ulid.Make().String()
	receipt, err := f.manager.Materializer().Materialize(context.Background(), replica.MaterializeInput{BaselineID: base.BaselineID, ReplicaID: id, Owner: f.request.Requester, Work: &coordinatorWork{id: "wrk_unknown_binding"}})
	if err == nil {
		t.Fatal("materialization unexpectedly succeeded")
	}
	if receipt.ReplicaID != id || receipt.BaselineID != base.BaselineID || receipt.Owner != f.request.Requester || receipt.LeaseID == "" || receipt.State != "unknown" {
		t.Fatalf("unknown materialization lost recovery binding: %+v, err=%v", receipt, err)
	}
	var state string
	if err := f.store.DB().QueryRow(`SELECT state FROM p_filesystem_replica WHERE id=?`, id).Scan(&state); err != nil || state != "unknown" {
		t.Fatalf("unknown materialization state not persisted: %q %v", state, err)
	}
}

func TestVerifyReplicaStateRejectsLeaseIDMirrorMismatch(t *testing.T) {
	f := newCheckoutFixture(t)
	createReplicaCoreMirror(t, f.store.DB())
	revision := f.bindSnapshotRevision(t)
	base, err := f.manager.Materializer().Baseline(context.Background(), replica.BaselineInput{Workspace: f.request.Workspace, Source: f.request.Snapshot, Revision: revision, Owner: f.request.Requester})
	if err != nil {
		t.Fatal(err)
	}
	id := "rep_" + ulid.Make().String()
	receipt, err := f.manager.Materializer().Materialize(context.Background(), replica.MaterializeInput{BaselineID: base.BaselineID, ReplicaID: id, Owner: f.request.Requester})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().Exec(`UPDATE res_replica_lease SET id=? WHERE replica=?`, "ls_"+ulid.Make().String(), id); err != nil {
		t.Fatal(err)
	}
	if err := f.manager.VerifyReplicaState(context.Background(), id, f.request.Requester, base.BaselineID, "materialized"); requireCode(t, err, errs.UnknownOutcome).Reason != "replica_lease_unknown" {
		t.Fatalf("lease ID mismatch was accepted: receipt=%+v err=%v", receipt, err)
	}
}

func TestReplicaCleanupAllowsReleasedBeforeWorkTerminal(t *testing.T) {
	f := newCheckoutFixture(t)
	createReplicaCoreMirror(t, f.store.DB())
	revision := f.bindSnapshotRevision(t)
	base, err := f.manager.Materializer().Baseline(context.Background(), replica.BaselineInput{Workspace: f.request.Workspace, Source: f.request.Snapshot, Revision: revision, Owner: f.request.Requester})
	if err != nil {
		t.Fatal(err)
	}
	id := "rep_" + ulid.Make().String()
	if _, err := f.manager.Materializer().Materialize(context.Background(), replica.MaterializeInput{BaselineID: base.BaselineID, ReplicaID: id, Owner: f.request.Requester, WorkRef: "wrk_still_running"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.manager.Materializer().Release(context.Background(), replica.ReleaseInput{ReplicaID: id, Owner: f.request.Requester, Disposition: "discard", ExpectedBaseline: base.BaselineID}); err != nil {
		t.Fatal(err)
	}
	if err := f.manager.Cleanup(context.Background(), replica.CleanupInput{ReplicaID: id, Owner: f.request.Requester}); err != nil {
		t.Fatalf("released Replica cleanup was blocked by nonterminal Work: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.config.Root, id)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("released Replica directory remains: %v", err)
	}
}

func TestReplicaBindingPreservesOpaqueIDWhenLeaseMirrorFails(t *testing.T) {
	f := newCheckoutFixture(t)
	createReplicaCoreMirror(t, f.store.DB())
	revision := f.bindSnapshotRevision(t)
	if _, err := f.manager.Checkout(context.Background(), f.request, &coordinatorWork{id: "wrk_binding_mirror"}); err != nil {
		t.Fatal(err)
	}
	base, err := f.manager.Materializer().Baseline(context.Background(), replica.BaselineInput{Workspace: f.request.Workspace, Source: f.request.Snapshot, Revision: revision, Owner: f.request.Requester})
	if err != nil {
		t.Fatal(err)
	}
	id := "rep_" + ulid.Make().String()
	if _, err := f.manager.Materializer().Materialize(context.Background(), replica.MaterializeInput{BaselineID: base.BaselineID, ReplicaID: id, Owner: f.request.Requester, CheckoutID: f.request.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().Exec(`UPDATE res_replica_lease SET id=? WHERE replica=?`, "ls_"+ulid.Make().String(), id); err != nil {
		t.Fatal(err)
	}
	binding, err := f.manager.ReplicaBindingForCheckout(context.Background(), f.request.ID)
	if binding.ReplicaID != id || binding.BaselineID != base.BaselineID || binding.Owner != f.request.Requester || err == nil {
		t.Fatalf("lease mismatch lost opaque binding: binding=%+v err=%v", binding, err)
	}
}

func TestReplicaBindingForWorkRetainsReleasedEvidence(t *testing.T) {
	f := newCheckoutFixture(t)
	createReplicaCoreMirror(t, f.store.DB())
	revision := f.bindSnapshotRevision(t)
	base, err := f.manager.Materializer().Baseline(context.Background(), replica.BaselineInput{Workspace: f.request.Workspace, Source: f.request.Snapshot, Revision: revision, Owner: f.request.Requester})
	if err != nil {
		t.Fatal(err)
	}
	id := "rep_" + ulid.Make().String()
	workRef := "wrk_work_binding"
	if _, err := f.manager.Materializer().Materialize(context.Background(), replica.MaterializeInput{BaselineID: base.BaselineID, ReplicaID: id, Owner: f.request.Requester, WorkRef: workRef}); err != nil {
		t.Fatal(err)
	}
	binding, err := f.manager.ReplicaBindingForWork(context.Background(), workRef, f.request.Workspace, f.request.Requester)
	if err != nil || binding.ReplicaID != id || binding.BaselineID != base.BaselineID || binding.Owner != f.request.Requester || binding.LeaseID == "" {
		t.Fatalf("materialized Work binding unavailable: binding=%+v err=%v", binding, err)
	}
	if _, err := f.manager.Materializer().Release(context.Background(), replica.ReleaseInput{ReplicaID: id, Owner: f.request.Requester, Disposition: "discard", ExpectedBaseline: base.BaselineID}); err != nil {
		t.Fatal(err)
	}
	binding, err = f.manager.ReplicaBindingForWork(context.Background(), workRef, f.request.Workspace, f.request.Requester)
	if err != nil || binding.ReplicaID != id || binding.BaselineID != base.BaselineID || binding.Owner != f.request.Requester {
		t.Fatalf("released Work binding evidence unavailable: binding=%+v err=%v", binding, err)
	}
}

func TestReplicaBindingForWorkRejectsAmbiguousRowsBeforeScopeCheck(t *testing.T) {
	f := newCheckoutFixture(t)
	createReplicaCoreMirror(t, f.store.DB())
	revision := f.bindSnapshotRevision(t)
	base, err := f.manager.Materializer().Baseline(context.Background(), replica.BaselineInput{Workspace: f.request.Workspace, Source: f.request.Snapshot, Revision: revision, Owner: f.request.Requester})
	if err != nil {
		t.Fatal(err)
	}
	workRef := "wrk_ambiguous"
	for _, id := range []string{"rep_" + ulid.Make().String(), "rep_" + ulid.Make().String()} {
		if _, err := f.manager.Materializer().Materialize(context.Background(), replica.MaterializeInput{BaselineID: base.BaselineID, ReplicaID: id, Owner: f.request.Requester, WorkRef: workRef}); err != nil {
			t.Fatal(err)
		}
	}
	binding, err := f.manager.ReplicaBindingForWork(context.Background(), workRef, f.request.Workspace, f.request.Requester)
	if binding.ReplicaID != "" || errs.Normalize(err) == nil || errs.Normalize(err).Reason != "replica_work_binding_ambiguous" {
		t.Fatalf("ambiguous Work binding exposed a cleanup capability: binding=%+v err=%v", binding, err)
	}
}

func createReplicaCoreMirror(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, schema := range []string{
		`CREATE TABLE res_replica_baseline (id TEXT PRIMARY KEY, workspace TEXT, source_ref TEXT, revision TEXT, manifest_ref TEXT, excludes TEXT, owner TEXT, resource_version INTEGER NOT NULL DEFAULT 0, captured_at INTEGER, UNIQUE(workspace,source_ref,revision))`,
		`CREATE TABLE res_replica (id TEXT PRIMARY KEY, workspace TEXT, owner TEXT, provider TEXT, materializer TEXT, baseline_id TEXT, baseline_ref TEXT, baseline_manifest_ref TEXT, mode TEXT, state TEXT, path_ref TEXT, manifest_ref TEXT, delta_ref TEXT, candidate_ref TEXT, work_ref TEXT, created_at INTEGER, materialized_at INTEGER, released_at INTEGER, version INTEGER NOT NULL DEFAULT 1)`,
		`CREATE TABLE res_replica_lease (id TEXT PRIMARY KEY, replica TEXT, owner TEXT, expires_at INTEGER, renewed_at INTEGER, released_at INTEGER)`,
		`CREATE TABLE res_replica_artifact (ref TEXT PRIMARY KEY, replica TEXT, kind TEXT, size INTEGER, digest TEXT, created_at INTEGER, released_at INTEGER)`,
	} {
		if _, err := db.Exec(schema); err != nil {
			t.Fatal(err)
		}
	}
}

type coordinatorWork struct {
	id       ids.WorkID
	intents  []any
	outcomes []error
}

func (w *coordinatorWork) ID() ids.WorkID             { return w.id }
func (*coordinatorWork) Stage(string, *host.Progress) {}
func (*coordinatorWork) Cancelled() <-chan struct{}   { return nil }
func (w *coordinatorWork) Intent(kind string, data any) (host.AttemptID, error) {
	w.intents = append(w.intents, data)
	return host.AttemptID("att_" + kind), nil
}
func (w *coordinatorWork) Outcome(_ host.AttemptID, _ any, err error) error {
	w.outcomes = append(w.outcomes, err)
	return nil
}

func TestResticManifestMaterializerCapturesNeutralDelta(t *testing.T) {
	f := newCheckoutFixture(t)
	provider := f.manager.Materializer()
	ctx := context.Background()
	revision := f.bindSnapshotRevision(t)
	base, err := provider.Baseline(ctx, replica.BaselineInput{
		Workspace: f.request.Workspace,
		Source:    f.request.Snapshot,
		Revision:  revision,
		Owner:     f.request.Requester,
	})
	if err != nil {
		t.Fatal(err)
	}

	replicaID := "rep_" + ulid.Make().String()
	receipt, err := provider.Materialize(ctx, replica.MaterializeInput{BaselineID: base.BaselineID, ReplicaID: replicaID, Owner: f.request.Requester, Mode: "manifest_copy", Destination: filepath.Join("/", "must-not-be-serialized")})
	if err == nil {
		t.Fatal("absolute destination unexpectedly accepted")
	}
	receipt, err = provider.Materialize(ctx, replica.MaterializeInput{BaselineID: base.BaselineID, ReplicaID: replicaID, Owner: f.request.Requester, Mode: "manifest_copy"})
	if err != nil {
		t.Fatal(err)
	}
	if receipt.PathRef != replicaID || receipt.LeaseID == "" || receipt.Provider != "restic+manifest_copy" {
		t.Fatalf("unexpected opaque receipt: %+v", receipt)
	}
	var baselineManifest, baselineManifestRef string
	if err := f.store.DB().QueryRow(`SELECT manifest,manifest_ref FROM p_filesystem_replica_baseline WHERE id=?`, base.BaselineID).Scan(&baselineManifest, &baselineManifestRef); err != nil {
		t.Fatal(err)
	}
	if baselineManifest != "[]" || baselineManifestRef != base.ManifestRef {
		t.Fatalf("baseline was mutated during materialization: manifest=%s ref=%s receipt=%+v", baselineManifest, baselineManifestRef, base)
	}
	encoded, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if string(encoded) == "" || containsAny(string(encoded), f.config.Root, string(filepath.Separator)+"tmp") {
		t.Fatalf("receipt leaked host path: %s", encoded)
	}

	path := filepath.Join(f.config.Root, replicaID, "restored.txt")
	if err := os.WriteFile(path, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	delta, err := provider.CaptureDelta(ctx, replica.CaptureDeltaInput{ReplicaID: replicaID, BaselineID: base.BaselineID, Owner: f.request.Requester})
	if err != nil {
		t.Fatal(err)
	}
	if len(delta.Changed) != 1 || delta.Changed[0].Path != "restored.txt" || delta.Changed[0].Artifact == nil || delta.ArtifactRef == nil {
		t.Fatalf("unexpected delta: %+v", delta)
	}
	if delta.Changed[0].Artifact.Ref == path || filepath.IsAbs(delta.Changed[0].Artifact.Ref) {
		t.Fatalf("delta artifact leaked path: %+v", delta.Changed[0].Artifact)
	}
	for i := 0; i < 20; i++ {
		if repeat, repeatErr := provider.CaptureDelta(ctx, replica.CaptureDeltaInput{ReplicaID: replicaID, BaselineID: base.BaselineID, Owner: f.request.Requester}); repeatErr != nil || repeat.ManifestRef != delta.ManifestRef {
			t.Fatalf("repeated capture was not idempotent at %d: %+v %v", i, repeat, repeatErr)
		}
	}

	release, err := provider.Release(ctx, replica.ReleaseInput{ReplicaID: replicaID, Owner: f.request.Requester, Disposition: "capture_delta", ExpectedBaseline: base.BaselineID})
	if err != nil {
		t.Fatal(err)
	}
	if release.State != "released" || release.DeltaRef == "" {
		t.Fatalf("unexpected release: %+v", release)
	}
	if err := f.manager.Cleanup(ctx, replica.CleanupInput{ReplicaID: replicaID, Owner: f.request.Requester}); err != nil {
		t.Fatal(err)
	}
	if err := f.manager.Cleanup(ctx, replica.CleanupInput{ReplicaID: replicaID, Owner: f.request.Requester}); err != nil {
		t.Fatalf("cleanup was not idempotent: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.config.Root, replicaID)); !os.IsNotExist(err) {
		t.Fatalf("cleanup left replica directory: %v", err)
	}
}

func TestReplicaRetainCanLaterBeDiscardedAfterCandidateRejection(t *testing.T) {
	f := newCheckoutFixture(t)
	provider := f.manager.Materializer()
	ctx := context.Background()
	revision := f.bindSnapshotRevision(t)
	base, err := provider.Baseline(ctx, replica.BaselineInput{Workspace: f.request.Workspace, Source: f.request.Snapshot, Revision: revision, Owner: f.request.Requester})
	if err != nil {
		t.Fatal(err)
	}

	id := "rep_" + ulid.Make().String()
	if _, err := provider.Materialize(ctx, replica.MaterializeInput{BaselineID: base.BaselineID, ReplicaID: id, Owner: f.request.Requester}); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.CaptureDelta(ctx, replica.CaptureDeltaInput{ReplicaID: id, BaselineID: base.BaselineID, Owner: f.request.Requester}); err != nil {
		t.Fatal(err)
	}
	retained, err := provider.Release(ctx, replica.ReleaseInput{ReplicaID: id, Owner: f.request.Requester, Disposition: "retain", ExpectedBaseline: base.BaselineID})
	if err != nil || retained.State != "retained" {
		t.Fatalf("retain=%+v err=%v", retained, err)
	}
	if err := os.WriteFile(filepath.Join(f.config.Root, id, "late-change.txt"), []byte("after capture"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.Release(ctx, replica.ReleaseInput{ReplicaID: id, Owner: f.request.Requester, Disposition: "discard", ExpectedBaseline: base.BaselineID}); requireCode(t, err, errs.Conflict).Reason != "replica_dirty" {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(f.config.Root, id, "late-change.txt")); err != nil {
		t.Fatal(err)
	}
	discarded, err := provider.Release(ctx, replica.ReleaseInput{ReplicaID: id, Owner: f.request.Requester, Disposition: "discard", ExpectedBaseline: base.BaselineID})
	if err != nil || discarded.State != "released" {
		t.Fatalf("discard=%+v err=%v", discarded, err)
	}
}

func TestReplicaMaterializeRetryIsIdempotentAndOwnerBound(t *testing.T) {
	f := newCheckoutFixture(t)
	provider := f.manager.Materializer()
	ctx := context.Background()
	revision := f.bindSnapshotRevision(t)
	base, err := provider.Baseline(ctx, replica.BaselineInput{Workspace: f.request.Workspace, Source: f.request.Snapshot, Revision: revision, Owner: f.request.Requester})
	if err != nil {
		t.Fatal(err)
	}

	id := "rep_" + ulid.Make().String()
	first, err := provider.Materialize(ctx, replica.MaterializeInput{BaselineID: base.BaselineID, ReplicaID: id, Owner: f.request.Requester})
	if err != nil {
		t.Fatal(err)
	}
	retry, err := provider.Materialize(ctx, replica.MaterializeInput{BaselineID: base.BaselineID, ReplicaID: id, Owner: f.request.Requester})
	if err != nil || retry.ReplicaID != first.ReplicaID || retry.LeaseID != first.LeaseID || retry.PathRef != first.PathRef {
		t.Fatalf("materialize retry=%+v err=%v first=%+v", retry, err, first)
	}

	otherOwner := string(ids.NewThread())
	if _, err := provider.CaptureDelta(ctx, replica.CaptureDeltaInput{ReplicaID: id, BaselineID: base.BaselineID, Owner: otherOwner}); requireCode(t, err, errs.PermissionDenied).Reason != "replica_owner_required" {
		t.Fatal(err)
	}
	if _, err := provider.Release(ctx, replica.ReleaseInput{ReplicaID: id, Owner: otherOwner, Disposition: "retain", ExpectedBaseline: base.BaselineID}); requireCode(t, err, errs.PermissionDenied).Reason != "replica_owner_required" {
		t.Fatal(err)
	}
	if _, err := f.manager.RenewLease(ctx, id, otherOwner, time.Minute); requireCode(t, err, errs.PermissionDenied).Reason != "replica_owner_required" {
		t.Fatal(err)
	}
	var state, owner string
	if err := f.store.DB().QueryRow(`SELECT state,owner FROM p_filesystem_replica WHERE id=?`, id).Scan(&state, &owner); err != nil {
		t.Fatal(err)
	}
	if state != "materialized" || owner != f.request.Requester {
		t.Fatalf("other owner changed Replica: state=%q owner=%q", state, owner)
	}
	if _, err := f.store.DB().Exec(`UPDATE p_filesystem_replica SET lease_expires_at=0 WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.Materialize(ctx, replica.MaterializeInput{BaselineID: base.BaselineID, ReplicaID: id, Owner: f.request.Requester}); requireCode(t, err, errs.Conflict).Reason != "replica_lease_lost" {
		t.Fatal(err)
	}
}

type replicaWorkFixture struct {
	intents   []string
	outcomes  []error
	intentErr error
}

func (w *replicaWorkFixture) ID() ids.WorkID             { return "w_replica_fixture" }
func (*replicaWorkFixture) Stage(string, *base.Progress) {}
func (*replicaWorkFixture) Cancelled() <-chan struct{}   { return nil }
func (w *replicaWorkFixture) Intent(kind string, _ any) (host.AttemptID, error) {
	w.intents = append(w.intents, kind)
	if w.intentErr != nil {
		return "", w.intentErr
	}
	return host.AttemptID("att_" + kind), nil
}
func (w *replicaWorkFixture) Outcome(_ host.AttemptID, _ any, err error) error {
	w.outcomes = append(w.outcomes, err)
	return nil
}

func TestReplicaMaterializerRecordsWorkForLifecycle(t *testing.T) {
	f := newCheckoutFixture(t)
	provider := f.manager.Materializer()
	ctx := context.Background()
	w := &replicaWorkFixture{}
	revision := f.bindSnapshotRevision(t)
	base, err := provider.Baseline(ctx, replica.BaselineInput{Workspace: f.request.Workspace, Source: f.request.Snapshot, Revision: revision, Owner: f.request.Requester})
	if err != nil {
		t.Fatal(err)
	}

	id := "rep_" + ulid.Make().String()
	if _, err := provider.Materialize(ctx, replica.MaterializeInput{BaselineID: base.BaselineID, ReplicaID: id, Owner: f.request.Requester, Work: w}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.config.Root, id, "restored.txt"), []byte("work change"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.CaptureDelta(ctx, replica.CaptureDeltaInput{ReplicaID: id, BaselineID: base.BaselineID, Owner: f.request.Requester, Work: w}); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.Release(ctx, replica.ReleaseInput{ReplicaID: id, Owner: f.request.Requester, Disposition: "capture_delta", Work: w}); err != nil {
		t.Fatal(err)
	}
	if len(w.intents) != 3 || len(w.outcomes) != 3 {
		t.Fatalf("unexpected Work lifecycle records: intents=%v outcomes=%v", w.intents, w.outcomes)
	}
}

func TestCaptureDeltaIntentFailureKeepsMaterializedState(t *testing.T) {
	f := newCheckoutFixture(t)
	provider := f.manager.Materializer()
	ctx := context.Background()
	revision := f.bindSnapshotRevision(t)
	base, err := provider.Baseline(ctx, replica.BaselineInput{Workspace: f.request.Workspace, Source: f.request.Snapshot, Revision: revision, Owner: f.request.Requester})
	if err != nil {
		t.Fatal(err)
	}

	id := "rep_" + ulid.Make().String()
	w := &replicaWorkFixture{}
	if _, err := provider.Materialize(ctx, replica.MaterializeInput{BaselineID: base.BaselineID, ReplicaID: id, Owner: f.request.Requester, Work: w}); err != nil {
		t.Fatal(err)
	}
	intentErr := errors.New("work intent unavailable")
	w.intentErr = intentErr
	if _, err := provider.CaptureDelta(ctx, replica.CaptureDeltaInput{ReplicaID: id, BaselineID: base.BaselineID, Owner: f.request.Requester, Work: w}); !errors.Is(err, intentErr) {
		t.Fatalf("intent error=%v, want %v", err, intentErr)
	}
	var state string
	if err := f.store.DB().QueryRow(`SELECT state FROM p_filesystem_replica WHERE id=?`, id).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "materialized" {
		t.Fatalf("intent failure changed Replica state to %q", state)
	}
}

func TestMaterializeRejectsBlockedCheckoutBinding(t *testing.T) {
	f := newCheckoutFixture(t)
	provider := f.manager.Materializer()
	ctx := context.Background()
	revision := f.bindSnapshotRevision(t)
	base, err := provider.Baseline(ctx, replica.BaselineInput{Workspace: f.request.Workspace, Source: f.request.Snapshot, Revision: revision, Owner: f.request.Requester})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.manager.Checkout(ctx, f.request, &checkoutWork{}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().Exec(`UPDATE p_filesystem_checkout SET method='blocked' WHERE id=?`, f.request.ID); err != nil {
		t.Fatal(err)
	}
	id := "rep_" + ulid.Make().String()
	if _, err := provider.Materialize(ctx, replica.MaterializeInput{BaselineID: base.BaselineID, ReplicaID: id, Owner: f.request.Requester, CheckoutID: f.request.ID}); requireCode(t, err, errs.Precondition).Reason != "checkout_method_unsupported" {
		t.Fatal(err)
	}
}

func TestResticProviderRejectsReplicaFromAnotherProvider(t *testing.T) {
	f := newCheckoutFixture(t)
	provider := f.manager.Materializer()
	ctx := context.Background()
	revision := f.bindSnapshotRevision(t)
	base, err := provider.Baseline(ctx, replica.BaselineInput{Workspace: f.request.Workspace, Source: f.request.Snapshot, Revision: revision, Owner: f.request.Requester})
	if err != nil {
		t.Fatal(err)
	}

	id := "rep_" + ulid.Make().String()
	if _, err := provider.Materialize(ctx, replica.MaterializeInput{BaselineID: base.BaselineID, ReplicaID: id, Owner: f.request.Requester}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().Exec(`UPDATE p_filesystem_replica SET provider='git+clone' WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.Inspect(ctx, replica.InspectInput{ReplicaID: id, Owner: f.request.Requester}); requireCode(t, err, errs.Conflict).Reason != "replica_provider_mismatch" {
		t.Fatal(err)
	}
}

func TestReplicaReleaseRejectsDiscardWithUncapturedChanges(t *testing.T) {
	f := newCheckoutFixture(t)
	provider := f.manager.Materializer()
	ctx := context.Background()
	revision := f.bindSnapshotRevision(t)
	base, err := provider.Baseline(ctx, replica.BaselineInput{Workspace: f.request.Workspace, Source: f.request.Snapshot, Revision: revision, Owner: f.request.Requester})
	if err != nil {
		t.Fatal(err)
	}

	id := "rep_" + ulid.Make().String()
	if _, err := provider.Materialize(ctx, replica.MaterializeInput{BaselineID: base.BaselineID, ReplicaID: id, Owner: f.request.Requester}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.config.Root, id, "restored.txt"), []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.Release(ctx, replica.ReleaseInput{ReplicaID: id, Owner: f.request.Requester, Disposition: "discard", ExpectedBaseline: base.BaselineID}); err == nil {
		t.Fatal("discard unexpectedly ignored uncaptured changes")
	} else if standard := requireCode(t, err, errs.Conflict); standard.Reason != "replica_dirty" {
		t.Fatalf("unexpected release error: %v", err)
	}
	if err := f.manager.Cleanup(ctx, replica.CleanupInput{ReplicaID: id, Owner: f.request.Requester}); err == nil {
		t.Fatal("cleanup unexpectedly removed active replica")
	}
}

func TestReplicaReleaseRequiresActiveLeaseCAS(t *testing.T) {
	t.Run("expired", func(t *testing.T) {
		f := newCheckoutFixture(t)
		provider := f.manager.Materializer()
		ctx := context.Background()
		revision := f.bindSnapshotRevision(t)
		baseline, err := provider.Baseline(ctx, replica.BaselineInput{Workspace: f.request.Workspace, Source: f.request.Snapshot, Revision: revision, Owner: f.request.Requester})
		if err != nil {
			t.Fatal(err)
		}
		id := "rep_" + ulid.Make().String()
		if _, err := provider.Materialize(ctx, replica.MaterializeInput{BaselineID: baseline.BaselineID, ReplicaID: id, Owner: f.request.Requester}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.store.DB().Exec(`UPDATE p_filesystem_replica SET lease_expires_at=0 WHERE id=?`, id); err != nil {
			t.Fatal(err)
		}
		if _, err := provider.Release(ctx, replica.ReleaseInput{ReplicaID: id, Owner: f.request.Requester, Disposition: "capture_delta"}); requireCode(t, err, errs.Conflict).Reason != "replica_lease_lost" {
			t.Fatal(err)
		}
		var state string
		if err := f.store.DB().QueryRow(`SELECT state FROM p_filesystem_replica WHERE id=?`, id).Scan(&state); err != nil || state != "materialized" {
			t.Fatalf("expired lease changed state: %q %v", state, err)
		}
	})

	t.Run("missing provider row", func(t *testing.T) {
		f := newCheckoutFixture(t)
		provider := f.manager.Materializer()
		ctx := context.Background()
		revision := f.bindSnapshotRevision(t)
		baseline, err := provider.Baseline(ctx, replica.BaselineInput{Workspace: f.request.Workspace, Source: f.request.Snapshot, Revision: revision, Owner: f.request.Requester})
		if err != nil {
			t.Fatal(err)
		}
		id := "rep_" + ulid.Make().String()
		if _, err := provider.Materialize(ctx, replica.MaterializeInput{BaselineID: baseline.BaselineID, ReplicaID: id, Owner: f.request.Requester}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.store.DB().Exec(`DELETE FROM p_filesystem_replica_lease WHERE replica=?`, id); err != nil {
			t.Fatal(err)
		}
		if _, err := provider.Release(ctx, replica.ReleaseInput{ReplicaID: id, Owner: f.request.Requester, Disposition: "capture_delta"}); requireCode(t, err, errs.UnknownOutcome).Reason != "replica_release_unknown" {
			t.Fatal(err)
		}
		var state string
		if err := f.store.DB().QueryRow(`SELECT state FROM p_filesystem_replica WHERE id=?`, id).Scan(&state); err != nil || state != "materialized" {
			t.Fatalf("missing lease changed state: %q %v", state, err)
		}
	})
}

func TestReplicaBaselineRequiresSnapshotRevision(t *testing.T) {
	f := newCheckoutFixture(t)
	ctx := context.Background()
	w := &coordinatorWork{id: "wrk_ordinary_checkout"}
	record, err := f.manager.Checkout(ctx, f.request, w)
	if err != nil || record.BaseSourceRevision != nil {
		t.Fatalf("old snapshot did not allow an ordinary checkout: %+v %v", record, err)
	}
	baseline, receipt, err := f.manager.PrepareReplica(ctx, f.request.Workspace, f.request.Snapshot, f.request.Requester, f.request.ID, w)
	if requireCode(t, err, errs.Unavailable).Reason != "replica_snapshot_revision_unbound" {
		t.Fatal(err)
	}
	if baseline.BaselineID != "" || receipt.ReplicaID != "" {
		t.Fatalf("replica unexpectedly persisted without a fixed Snapshot revision: %+v %+v", baseline, receipt)
	}
}

func TestReplicaBaselineRejectsStaleSourceRevision(t *testing.T) {
	f := newCheckoutFixture(t)
	f.bindSnapshotRevision(t)
	_, err := f.manager.Materializer().Baseline(context.Background(), replica.BaselineInput{Workspace: f.request.Workspace, Source: f.request.Snapshot, Revision: "rev-old", Owner: f.request.Requester})
	if requireCode(t, err, errs.Conflict).Reason != "replica_source_changed" {
		t.Fatal(err)
	}
}

func TestReplicaBaselineRejectsCoreMirrorMismatch(t *testing.T) {
	f := newCheckoutFixture(t)
	revision := f.bindSnapshotRevision(t)
	for _, schema := range []string{
		`CREATE TABLE res_replica_baseline (id TEXT PRIMARY KEY, workspace TEXT, source_ref TEXT, revision TEXT, manifest_ref TEXT, excludes TEXT, owner TEXT, resource_version INTEGER NOT NULL DEFAULT 0, captured_at INTEGER, UNIQUE(workspace,source_ref,revision))`,
		`CREATE TABLE res_replica (id TEXT PRIMARY KEY, workspace TEXT, owner TEXT, provider TEXT, materializer TEXT, baseline_id TEXT, baseline_ref TEXT, baseline_manifest_ref TEXT, mode TEXT, state TEXT, path_ref TEXT, manifest_ref TEXT, delta_ref TEXT, candidate_ref TEXT, work_ref TEXT, created_at INTEGER, materialized_at INTEGER, released_at INTEGER, version INTEGER NOT NULL DEFAULT 1)`,
		`CREATE TABLE res_replica_lease (id TEXT PRIMARY KEY, replica TEXT, owner TEXT, expires_at INTEGER, renewed_at INTEGER, released_at INTEGER)`,
		`CREATE TABLE res_replica_artifact (ref TEXT PRIMARY KEY, replica TEXT, kind TEXT, size INTEGER, digest TEXT, created_at INTEGER, released_at INTEGER)`,
	} {
		if _, err := f.store.DB().Exec(schema); err != nil {
			t.Fatal(err)
		}
	}
	provider := f.manager.Materializer()
	input := replica.BaselineInput{Workspace: f.request.Workspace, Source: f.request.Snapshot, Revision: revision, Owner: f.request.Requester}
	base, err := provider.Baseline(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().Exec(`UPDATE res_replica_baseline SET manifest_ref='manifest_other' WHERE id=?`, base.BaselineID); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.Baseline(context.Background(), input); requireCode(t, err, errs.Conflict).Reason != "replica_baseline_core_mismatch" {
		t.Fatal(err)
	}
}

func containsAny(value string, needles ...string) bool {
	for _, needle := range needles {
		if needle != "" && len(needle) > 1 && contains(value, needle) {
			return true
		}
	}
	return false
}

func contains(value, needle string) bool {
	for i := 0; i+len(needle) <= len(value); i++ {
		if value[i:i+len(needle)] == needle {
			return true
		}
	}
	return false
}

func TestReplicaMaterializerMirrorsCoreOpaqueFacts(t *testing.T) {
	f := newCheckoutFixture(t)
	for _, schema := range []string{
		`CREATE TABLE res_replica_baseline (id TEXT PRIMARY KEY, workspace TEXT, source_ref TEXT, revision TEXT, manifest_ref TEXT, excludes TEXT, owner TEXT, resource_version INTEGER NOT NULL DEFAULT 0, captured_at INTEGER, UNIQUE(workspace,source_ref,revision))`,
		`CREATE TABLE res_replica (id TEXT PRIMARY KEY, workspace TEXT, owner TEXT, provider TEXT, materializer TEXT, baseline_id TEXT, baseline_ref TEXT, baseline_manifest_ref TEXT, mode TEXT, state TEXT, path_ref TEXT, manifest_ref TEXT, delta_ref TEXT, candidate_ref TEXT, work_ref TEXT, created_at INTEGER, materialized_at INTEGER, released_at INTEGER, version INTEGER NOT NULL DEFAULT 1)`,
		`CREATE TABLE res_replica_lease (id TEXT PRIMARY KEY, replica TEXT, owner TEXT, expires_at INTEGER, renewed_at INTEGER, released_at INTEGER)`,
		`CREATE TABLE res_replica_artifact (ref TEXT PRIMARY KEY, replica TEXT, kind TEXT, size INTEGER, digest TEXT, created_at INTEGER, released_at INTEGER)`,
	} {
		if _, err := f.store.DB().Exec(schema); err != nil {
			t.Fatal(err)
		}
	}
	provider := f.manager.Materializer()
	ctx := context.Background()
	revision := f.bindSnapshotRevision(t)
	base, err := provider.Baseline(ctx, replica.BaselineInput{Workspace: f.request.Workspace, Source: f.request.Snapshot, Revision: revision, Owner: f.request.Requester})
	if err != nil {
		t.Fatal(err)
	}

	var coreBaseline string
	if err := f.store.DB().QueryRow(`SELECT id FROM res_replica_baseline WHERE id=?`, base.BaselineID).Scan(&coreBaseline); err != nil || coreBaseline != base.BaselineID {
		t.Fatalf("core baseline missing: %q %v", coreBaseline, err)
	}
	id := "rep_" + ulid.Make().String()
	if _, err := provider.Materialize(ctx, replica.MaterializeInput{BaselineID: base.BaselineID, ReplicaID: id, Owner: f.request.Requester}); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := f.store.DB().QueryRow(`SELECT state FROM res_replica WHERE id=?`, id).Scan(&state); err != nil || state != "materialized" {
		t.Fatalf("core materialized state missing: %q %v", state, err)
	}
	if err := os.WriteFile(filepath.Join(f.config.Root, id, "restored.txt"), []byte("core change"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.CaptureDelta(ctx, replica.CaptureDeltaInput{ReplicaID: id, BaselineID: base.BaselineID, Owner: f.request.Requester}); err != nil {
		t.Fatal(err)
	}
	var artifactCount int
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM res_replica_artifact WHERE replica=?`, id).Scan(&artifactCount); err != nil || artifactCount < 2 {
		t.Fatalf("core artifact facts missing: %d %v", artifactCount, err)
	}
	if _, err := provider.Release(ctx, replica.ReleaseInput{ReplicaID: id, Owner: f.request.Requester, Disposition: "capture_delta"}); err != nil {
		t.Fatal(err)
	}
	if err := f.manager.Cleanup(ctx, replica.CleanupInput{ReplicaID: id, Owner: f.request.Requester}); err != nil {
		t.Fatal(err)
	}
	var released sql.NullInt64
	if err := f.store.DB().QueryRow(`SELECT released_at FROM res_replica_artifact WHERE replica=? LIMIT 1`, id).Scan(&released); err != nil || !released.Valid {
		t.Fatalf("core artifact release missing: %v", err)
	}
}
