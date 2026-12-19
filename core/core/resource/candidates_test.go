package resource

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/wqfc09/unimi/core/contract/base"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/roles/replica"
	"github.com/wqfc09/unimi/core/core/authz"
)

func TestSubmitCopiesPrivateCheckoutAndRejectPersistsNote(t *testing.T) {
	f := setup(t)
	project := filepath.Join(f.root, "project")
	mkdir(t, project)
	ws, err := f.manager.Register(f.ctx, input("project", "project"))
	if err != nil {
		t.Fatal(err)
	}
	ensureCheckoutTable(t, f)
	snapshot := "S-0001"
	if _, err := f.state.DB().Exec(`INSERT INTO res_snapshot(id,workspace,reason,created_op,created_at) VALUES(?,?, 'manual','op_fixture',1)`, snapshot, ws.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.state.DB().Exec(`UPDATE res_workspace SET latest_snapshot=? WHERE id=?`, snapshot, ws.ID); err != nil {
		t.Fatal(err)
	}
	baseSourceRevision, err := f.manager.SourceRevision(f.ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	checkout := "co_" + ulid.Make().String()
	requester := string(ids.NewThread())
	checkoutPath := filepath.Join(f.home, "checkouts", checkout)
	if err := os.MkdirAll(checkoutPath, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checkoutPath, "changed.txt"), []byte("candidate"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.state.DB().Exec(`INSERT INTO p_filesystem_checkout(id,workspace,snapshot,requester,method,location,freshness,path,base_resource_version,base_source_revision,created_at) VALUES(?,?,?,'`+requester+`','restic_restore','local','available',?,?,?,1)`, checkout, ws.ID, snapshot, checkoutPath, 1, baseSourceRevision); err != nil {
		t.Fatal(err)
	}
	w := &candidateWork{}
	caller := authz.WithPrincipal(context.Background(), authz.Principal{ID: string(ids.NewPrincipal()), AgentThread: requester, Access: authz.Access{Owner: true}})
	receipt, err := f.manager.Submit(caller, SubmitInput{Workspace: ws.ID, CheckoutID: checkout}, w)
	if err != nil {
		t.Fatal(err)
	}
	if receipt.State != "clean" || receipt.PayloadKind != "file_set" || receipt.BaseSnapshot != snapshot || len(w.intents) != 1 || len(w.outcomes) != 1 || w.outcomes[0] != nil {
		t.Fatalf("receipt=%+v work=%+v", receipt, w)
	}
	repeated, err := f.manager.Submit(caller, SubmitInput{Workspace: ws.ID, CheckoutID: checkout}, nil)
	if err != nil || repeated.ID != receipt.ID {
		t.Fatalf("repeat receipt=%+v err=%v", repeated, err)
	}
	secondCheckout := "co_" + ulid.Make().String()
	secondPath := filepath.Join(f.home, "checkouts", secondCheckout)
	if err := os.MkdirAll(secondPath, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(secondPath, "other.txt"), []byte("candidate-2"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.state.DB().Exec(`INSERT INTO p_filesystem_checkout(id,workspace,snapshot,requester,method,location,freshness,path,base_resource_version,base_source_revision,created_at) VALUES(?,?,?,'`+requester+`','restic_restore','local','available',?,?,?,1)`, secondCheckout, ws.ID, snapshot, secondPath, 1, baseSourceRevision); err != nil {
		t.Fatal(err)
	}
	second, err := f.manager.Submit(caller, SubmitInput{Workspace: ws.ID, CheckoutID: secondCheckout}, nil)
	if err != nil || second.State != "conflict" {
		t.Fatalf("same baseline second=%+v err=%v", second, err)
	}
	var artifact string
	if err := f.state.DB().QueryRow(`SELECT payload_artifact FROM res_candidate WHERE id=?`, receipt.ID).Scan(&artifact); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(artifact, "changed.txt")); err != nil || string(data) != "candidate" {
		t.Fatalf("artifact=%q err=%v", data, err)
	}
	if _, err := f.manager.Reject(context.Background(), CandidateRejectInput{Workspace: ws.ID, Candidate: receipt.ID, Note: "not ready"}); err != nil {
		t.Fatal(err)
	}
	var state, note string
	if err := f.state.DB().QueryRow(`SELECT state,reject_note FROM res_candidate WHERE id=?`, receipt.ID).Scan(&state, &note); err != nil {
		t.Fatal(err)
	}
	if state != "rejected" || note != "not ready" {
		t.Fatalf("state=%q note=%q", state, note)
	}
}

func TestSubmitKeepsThreeWayConflictReferences(t *testing.T) {
	f := setup(t)
	project := filepath.Join(f.root, "project")
	mkdir(t, project)
	ws, err := f.manager.Register(f.ctx, input("project", "project"))
	if err != nil {
		t.Fatal(err)
	}
	ensureCheckoutTable(t, f)
	if _, err := f.state.DB().Exec(`INSERT INTO res_snapshot(id,workspace,reason,created_op,created_at) VALUES(?,?, 'manual','op_fixture',1), (?,?,'manual','op_fixture',2)`, "S-0001", ws.ID, "S-0002", ws.ID); err != nil {
		t.Fatal(err)
	}
	baseSourceRevision, err := f.manager.SourceRevision(f.ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.state.DB().Exec(`UPDATE res_workspace SET latest_snapshot='S-0002' WHERE id=?`, ws.ID); err != nil {
		t.Fatal(err)
	}
	checkout := "co_" + ulid.Make().String()
	requester := string(ids.NewThread())
	checkoutPath := filepath.Join(f.home, "checkouts", checkout)
	if err := os.MkdirAll(checkoutPath, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checkoutPath, "changed.txt"), []byte("candidate"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.state.DB().Exec(`INSERT INTO p_filesystem_checkout(id,workspace,snapshot,requester,method,location,freshness,path,base_resource_version,base_source_revision,created_at) VALUES(?,?,?,'`+requester+`','restic_restore','local','available',?,?,?,1)`, checkout, ws.ID, "S-0001", checkoutPath, 1, baseSourceRevision); err != nil {
		t.Fatal(err)
	}
	caller := authz.WithPrincipal(context.Background(), authz.Principal{ID: string(ids.NewPrincipal()), AgentThread: requester, Access: authz.Access{Owner: true}})
	receipt, err := f.manager.Submit(caller, SubmitInput{Workspace: ws.ID, CheckoutID: checkout}, &candidateWork{})
	if err != nil {
		t.Fatal(err)
	}
	if receipt.State != "conflict" {
		t.Fatalf("receipt=%+v", receipt)
	}
	var conflict string
	if err := f.state.DB().QueryRow(`SELECT conflict FROM res_candidate WHERE id=?`, receipt.ID).Scan(&conflict); err != nil {
		t.Fatal(err)
	}
	var refs map[string]map[string]any
	if err := json.Unmarshal([]byte(conflict), &refs); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"base", "candidate", "current"} {
		if refs[key] == nil {
			t.Fatalf("missing %s reference: %s", key, conflict)
		}
	}
	var sourcePath string
	if err := f.state.DB().QueryRow(`SELECT source_path FROM res_workspace WHERE id=?`, ws.ID).Scan(&sourcePath); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(sourcePath); err != nil {
		t.Fatal(err)
	}
}

func TestSubmitDetectsAuthoritativeSourceEdit(t *testing.T) {
	f := setup(t)
	project := filepath.Join(f.root, "project")
	mkdir(t, project)
	if err := os.WriteFile(filepath.Join(project, "source.txt"), []byte("base"), 0600); err != nil {
		t.Fatal(err)
	}
	ws, err := f.manager.Register(f.ctx, input("project", "project"))
	if err != nil {
		t.Fatal(err)
	}
	ensureCheckoutTable(t, f)
	if _, err := f.state.DB().Exec(`INSERT INTO res_snapshot(id,workspace,reason,created_op,created_at) VALUES(?,?, 'manual','op_fixture',1)`, "S-0001", ws.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.state.DB().Exec(`UPDATE res_workspace SET latest_snapshot=? WHERE id=?`, "S-0001", ws.ID); err != nil {
		t.Fatal(err)
	}
	baseRevision, err := f.manager.SourceRevision(f.ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	checkout := "co_" + ulid.Make().String()
	checkoutPath := filepath.Join(f.home, "checkouts", checkout)
	if err := os.MkdirAll(checkoutPath, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checkoutPath, "candidate.txt"), []byte("candidate"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.state.DB().Exec(`INSERT INTO p_filesystem_checkout(id,workspace,snapshot,requester,method,location,freshness,path,base_resource_version,base_source_revision,created_at) VALUES(?,?,?,'`+string(ids.NewThread())+`','restic_restore','local','available',?,?,?,1)`, checkout, ws.ID, "S-0001", checkoutPath, 1, baseRevision); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, "source.txt"), []byte("edited after checkout"), 0600); err != nil {
		t.Fatal(err)
	}
	requester := string(ids.NewThread())
	if _, err := f.state.DB().Exec(`UPDATE p_filesystem_checkout SET requester=? WHERE id=?`, requester, checkout); err != nil {
		t.Fatal(err)
	}
	caller := authz.WithPrincipal(context.Background(), authz.Principal{ID: string(ids.NewPrincipal()), AgentThread: requester, Access: authz.Access{Owner: true}})
	receipt, err := f.manager.Submit(caller, SubmitInput{Workspace: ws.ID, CheckoutID: checkout}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if receipt.State != "conflict" {
		t.Fatalf("source edit was treated as clean: %+v", receipt)
	}
	var conflict string
	if err := f.state.DB().QueryRow(`SELECT conflict FROM res_candidate WHERE id=?`, receipt.ID).Scan(&conflict); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(conflict, "source_revision") {
		t.Fatalf("source revision references missing from conflict: %s", conflict)
	}
}

func TestSubmitReplicaConsumesChangeSetAndRejectReleasesReplica(t *testing.T) {
	f := setup(t)
	project := filepath.Join(f.root, "project")
	mkdir(t, project)
	ws, err := f.manager.Register(f.ctx, input("project", "project"))
	if err != nil {
		t.Fatal(err)
	}
	snapshot := "S-0001"
	if _, err := f.state.DB().Exec(`INSERT INTO res_snapshot(id,workspace,reason,created_op,created_at) VALUES(?,?, 'manual','op_fixture',1)`, snapshot, ws.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.state.DB().Exec(`UPDATE res_workspace SET latest_snapshot=? WHERE id=?`, snapshot, ws.ID); err != nil {
		t.Fatal(err)
	}
	revision, err := f.manager.SourceRevision(f.ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	owner := string(ids.NewThread())
	baseline := "base_" + ulid.Make().String()
	replicaID := "rep_" + ulid.Make().String()
	lease := "ls_" + ulid.Make().String()
	now := time.Now().UTC().UnixMilli()
	for _, query := range []struct {
		stmt string
		args []any
	}{
		{`INSERT INTO res_replica_baseline(id,workspace,source_ref,revision,manifest_ref,excludes,owner,resource_version,captured_at) VALUES(?,?,?,?,?,?,?,?,?)`, []any{baseline, ws.ID, snapshot, revision, "manifest_fixture", `[]`, owner, ws.Version, now}},
		{`INSERT INTO res_replica(id,workspace,owner,provider,materializer,baseline_id,baseline_ref,mode,state,path_ref,created_at,version) VALUES(?,?,?,?,?,?,?,?,?,?,?,1)`, []any{replicaID, ws.ID, owner, "fixture", "replica.materializer@1", baseline, "manifest_fixture", "manifest_copy", "materialized", replicaID, now}},
		{`INSERT INTO res_replica_lease(id,replica,owner,expires_at,renewed_at) VALUES(?,?,?,?,?)`, []any{lease, replicaID, owner, now + 60000, now}},
	} {
		if _, err := f.state.DB().Exec(query.stmt, query.args...); err != nil {
			t.Fatal(err)
		}
	}
	provider := &candidateReplicaProvider{db: f.state.DB(), replicaID: replicaID, baselineID: baseline}
	f.manager.BindReplicaMaterializer(provider)
	caller := authz.WithPrincipal(context.Background(), authz.Principal{ID: string(ids.NewPrincipal()), AgentThread: owner, Access: authz.Access{Owner: true}})
	if _, err := f.state.DB().Exec(`INSERT INTO res_replica_artifact(ref,replica,kind,size,created_at) VALUES(?,?,?,?,?)`, "art_01ARZ3NDEKTSV4RRFFQ69G5FAV", replicaID, "change_set", 1, now); err != nil {
		t.Fatal(err)
	}
	receipt, err := f.manager.Submit(caller, SubmitInput{Workspace: ws.ID, ReplicaID: replicaID}, nil)
	if err != nil || receipt.PayloadKind != "patch" || receipt.State != "clean" {
		t.Fatalf("receipt=%+v err=%v", receipt, err)
	}
	var state, payloadKind, payloadRef string
	if err := f.state.DB().QueryRow(`SELECT state,payload_kind,payload_ref FROM res_candidate WHERE id=?`, receipt.ID).Scan(&state, &payloadKind, &payloadRef); err != nil {
		t.Fatal(err)
	}
	if state != "clean" || payloadKind != "patch" || payloadRef != "art_01ARZ3NDEKTSV4RRFFQ69G5FAV" {
		t.Fatalf("candidate state=%q kind=%q ref=%q", state, payloadKind, payloadRef)
	}
	var replicaState string
	if err := f.state.DB().QueryRow(`SELECT state FROM res_replica WHERE id=?`, replicaID).Scan(&replicaState); err != nil || replicaState != "retained" {
		t.Fatalf("replica state=%q err=%v", replicaState, err)
	}
	other := authz.WithPrincipal(context.Background(), authz.Principal{ID: string(ids.NewPrincipal()), AgentThread: string(ids.NewThread()), Access: authz.Access{Owner: true}})
	if _, err := f.manager.Reject(other, CandidateRejectInput{Workspace: ws.ID, Candidate: receipt.ID, Note: "wrong owner"}); reason(err) != "candidate_replica_owner_required" {
		t.Fatalf("cross-owner reject err=%v", err)
	}
	if _, err := f.state.DB().Exec(`UPDATE res_replica SET state='released',released_at=?,candidate_ref=NULL WHERE id=?`, time.Now().UTC().UnixMilli(), replicaID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.manager.Reject(caller, CandidateRejectInput{Workspace: ws.ID, Candidate: receipt.ID, Note: "reject fixture"}); err != nil {
		t.Fatal(err)
	}
	if err := f.state.DB().QueryRow(`SELECT state FROM res_replica WHERE id=?`, replicaID).Scan(&replicaState); err != nil || replicaState != "released" {
		t.Fatalf("replica release state=%q err=%v", replicaState, err)
	}
	if provider.cleanupCalls != 1 {
		t.Fatalf("replica cleanup calls=%d", provider.cleanupCalls)
	}
}

func TestSubmitReplicaConcurrentCallsAreIdempotent(t *testing.T) {
	f := setup(t)
	project := filepath.Join(f.root, "project")
	mkdir(t, project)
	ws, err := f.manager.Register(f.ctx, input("project", "project"))
	if err != nil {
		t.Fatal(err)
	}
	snapshot := "S-0001"
	if _, err := f.state.DB().Exec(`INSERT INTO res_snapshot(id,workspace,reason,created_op,created_at) VALUES(?,?, 'manual','op_fixture',1)`, snapshot, ws.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.state.DB().Exec(`UPDATE res_workspace SET latest_snapshot=? WHERE id=?`, snapshot, ws.ID); err != nil {
		t.Fatal(err)
	}
	revision, err := f.manager.SourceRevision(f.ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	owner := string(ids.NewThread())
	baseline := "base_" + ulid.Make().String()
	replicaID := "rep_" + ulid.Make().String()
	lease := "ls_" + ulid.Make().String()
	now := time.Now().UTC().UnixMilli()
	if _, err := f.state.DB().Exec(`INSERT INTO res_replica_baseline(id,workspace,source_ref,revision,manifest_ref,excludes,owner,resource_version,captured_at) VALUES(?,?,?,?,?,?,?,?,?)`, baseline, ws.ID, snapshot, revision, "manifest_fixture", `[]`, owner, ws.Version, now); err != nil {
		t.Fatal(err)
	}
	if _, err := f.state.DB().Exec(`INSERT INTO res_replica(id,workspace,owner,provider,materializer,baseline_id,baseline_ref,mode,state,path_ref,created_at,version) VALUES(?,?,?,?,?,?,?,?,?,?,?,1)`, replicaID, ws.ID, owner, "fixture", "replica.materializer@1", baseline, "manifest_fixture", "manifest_copy", "materialized", replicaID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := f.state.DB().Exec(`INSERT INTO res_replica_lease(id,replica,owner,expires_at,renewed_at) VALUES(?,?,?,?,?)`, lease, replicaID, owner, now+60000, now); err != nil {
		t.Fatal(err)
	}
	artifact := "art_01ARZ3NDEKTSV4RRFFQ69G5FAV"
	if _, err := f.state.DB().Exec(`INSERT INTO res_replica_artifact(ref,replica,kind,size,created_at) VALUES(?,?,?,?,?)`, artifact, replicaID, "change_set", 1, now); err != nil {
		t.Fatal(err)
	}
	f.manager.BindReplicaMaterializer(&candidateReplicaProvider{db: f.state.DB(), replicaID: replicaID, baselineID: baseline})
	caller := authz.WithPrincipal(context.Background(), authz.Principal{ID: string(ids.NewPrincipal()), AgentThread: owner, Access: authz.Access{Owner: true}})
	type result struct {
		candidate CandidateSummary
		err       error
	}
	results := make(chan result, 2)
	for i := 0; i < 2; i++ {
		go func() {
			candidate, submitErr := f.manager.Submit(caller, SubmitInput{Workspace: ws.ID, ReplicaID: replicaID}, nil)
			results <- result{candidate: candidate, err: submitErr}
		}()
	}
	first, second := <-results, <-results
	if first.err != nil || second.err != nil || first.candidate.ID == "" || first.candidate.ID != second.candidate.ID {
		t.Fatalf("first=%+v second=%+v", first, second)
	}
	var count int
	if err := f.state.DB().QueryRow(`SELECT count(*) FROM res_candidate WHERE replica_id=?`, replicaID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("candidate count=%d err=%v", count, err)
	}
}

func TestReconcileDirectReplicaSubmitUsesReplicaBinding(t *testing.T) {
	f := setup(t)
	mkdir(t, filepath.Join(f.root, "project"))
	ws, err := f.manager.Register(f.ctx, input("project", "project"))
	if err != nil {
		t.Fatal(err)
	}
	snapshot := "S-0001"
	if _, err := f.state.DB().Exec(`INSERT INTO res_snapshot(id,workspace,reason,created_op,created_at) VALUES(?,?, 'manual','op_fixture',1)`, snapshot, ws.ID); err != nil {
		t.Fatal(err)
	}
	owner := string(ids.NewThread())
	baseline := "base_" + ulid.Make().String()
	replicaID := "rep_" + ulid.Make().String()
	candidateID := "cand_" + ulid.Make().String()
	artifact := "art_" + ulid.Make().String()
	now := time.Now().UTC().UnixMilli()
	for _, query := range []struct {
		stmt string
		args []any
	}{
		{`INSERT INTO res_replica_baseline(id,workspace,source_ref,revision,manifest_ref,excludes,owner,resource_version,captured_at) VALUES(?,?,?,?,?,?,?,?,?)`, []any{baseline, ws.ID, snapshot, "rev-1", "manifest_fixture", `[]`, owner, ws.Version, now}},
		{`INSERT INTO res_replica(id,workspace,owner,provider,materializer,baseline_id,baseline_ref,mode,state,path_ref,candidate_ref,created_at,version) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,1)`, []any{replicaID, ws.ID, owner, "fixture", "replica.materializer@1", baseline, "manifest_fixture", "manifest_copy", "retained", replicaID, candidateID, now}},
		{`INSERT INTO res_replica_artifact(ref,replica,kind,size,created_at) VALUES(?,?,?,?,?)`, []any{artifact, replicaID, "change_set", 1, now}},
		{`INSERT INTO res_candidate(id,workspace,base_snapshot,origin_kind,origin_ref,payload_kind,payload_ref,state,created_op,created_at,payload_artifact,replica_id) VALUES(?,?,?,?,?,'patch',?,'clean',?,?,?,?)`, []any{candidateID, ws.ID, snapshot, "agent", owner, artifact, "op_fixture", now, artifact, replicaID}},
	} {
		if _, err := f.state.DB().Exec(query.stmt, query.args...); err != nil {
			t.Fatal(err)
		}
	}
	intent, err := json.Marshal(candidateSubmitPlan{Candidate: candidateID, Workspace: ws.ID, BaseSnapshot: snapshot, ReplicaID: replicaID})
	if err != nil {
		t.Fatal(err)
	}
	record := host.WorkRecord{ID: ids.NewWork(), Name: "workspace.submit", Workspace: ws.ID, Attempts: []host.AttemptRecord{{ID: ids.NewAttempt(), Kind: "candidate.submit", Intent: intent}}}
	observations, err := f.manager.Reconcile(f.ctx, []host.WorkRecord{record})
	if err != nil || len(observations) != 1 || observations[0].State != host.ObservationSucceeded {
		t.Fatalf("direct replica reconcile=%+v err=%v", observations, err)
	}
	if _, err := f.state.DB().Exec(`DELETE FROM res_candidate WHERE id=?`, candidateID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.state.DB().Exec(`UPDATE res_replica SET candidate_ref=NULL WHERE id=?`, replicaID); err != nil {
		t.Fatal(err)
	}
	observations, err = f.manager.Reconcile(f.ctx, []host.WorkRecord{record})
	if err != nil || len(observations) != 1 || observations[0].Err == nil || observations[0].Err.Reason != "replica_candidate_not_persisted" {
		t.Fatalf("direct replica missing reconcile=%+v err=%v", observations, err)
	}
}

type candidateReplicaProvider struct {
	db           *sql.DB
	replicaID    string
	baselineID   string
	cleanupCalls int
}

func (*candidateReplicaProvider) Baseline(context.Context, replica.BaselineInput) (replica.BaselineReceipt, error) {
	panic("unexpected Baseline")
}
func (*candidateReplicaProvider) Materialize(context.Context, replica.MaterializeInput) (replica.ReplicaReceipt, error) {
	panic("unexpected Materialize")
}
func (p *candidateReplicaProvider) CaptureDelta(context.Context, replica.CaptureDeltaInput) (replica.DeltaReceipt, error) {
	return replica.DeltaReceipt{ReplicaID: p.replicaID, BaselineID: p.baselineID, ArtifactRef: &replica.ArtifactRef{Ref: "art_01ARZ3NDEKTSV4RRFFQ69G5FAV", Kind: "change_set"}}, nil
}
func (p *candidateReplicaProvider) Release(_ context.Context, in replica.ReleaseInput) (replica.ReleaseReceipt, error) {
	now := time.Now().UTC().UnixMilli()
	if in.Disposition == "retain" {
		if _, err := p.db.Exec(`UPDATE res_replica SET state='retained',released_at=? WHERE id=?`, now, in.ReplicaID); err != nil {
			return replica.ReleaseReceipt{}, err
		}
	} else {
		if _, err := p.db.Exec(`UPDATE res_replica SET state='released',released_at=? WHERE id=?`, now, in.ReplicaID); err != nil {
			return replica.ReleaseReceipt{}, err
		}
	}
	if _, err := p.db.Exec(`UPDATE res_replica_lease SET released_at=? WHERE replica=?`, now, in.ReplicaID); err != nil {
		return replica.ReleaseReceipt{}, err
	}
	return replica.ReleaseReceipt{ReplicaID: in.ReplicaID, State: map[bool]string{true: "retained", false: "released"}[in.Disposition == "retain"]}, nil
}
func (*candidateReplicaProvider) Capabilities() []host.Capability { return nil }
func (p *candidateReplicaProvider) Cleanup(context.Context, replica.CleanupInput) error {
	p.cleanupCalls++
	return nil
}

type candidateWork struct {
	intents  []candidateSubmitPlan
	outcomes []error
}

func ensureCheckoutTable(t *testing.T, f fixture) {
	t.Helper()
	if _, err := f.state.DB().Exec(`CREATE TABLE p_filesystem_checkout (id TEXT PRIMARY KEY, workspace TEXT NOT NULL, snapshot TEXT NOT NULL, requester TEXT NOT NULL, method TEXT NOT NULL, location TEXT, freshness TEXT NOT NULL, backfill_work TEXT, path TEXT, stale_note TEXT, base_resource_version INTEGER, base_source_revision TEXT, created_at INTEGER NOT NULL, released_at INTEGER)`); err != nil {
		t.Fatal(err)
	}
}

func (*candidateWork) ID() base.WorkID              { return "w_fixture" }
func (*candidateWork) Stage(string, *base.Progress) {}
func (*candidateWork) Cancelled() <-chan struct{}   { return nil }
func (w *candidateWork) Intent(_ string, data any) (base.AttemptID, error) {
	w.intents = append(w.intents, data.(candidateSubmitPlan))
	return "att_fixture", nil
}
func (w *candidateWork) Outcome(_ base.AttemptID, _ any, err error) error {
	w.outcomes = append(w.outcomes, err)
	return nil
}
