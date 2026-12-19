package collab

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
)

func TestPlanCASAndHostEvidence(t *testing.T) {
	ctx := context.Background()
	f := newCollabFixture(t)
	m := f.module(t, f.owner)
	in := PlanUpdateInput{Workspace: "ws_local", Session: f.session, Goal: "交接前完成本机任务", State: "active", Steps: []PlanStep{{Ordinal: 1, Title: "核实结果", State: "todo"}}}
	result, err := m.planUpdate(ctx, in, nil)
	if err != nil {
		t.Fatal(err)
	}
	p := result.(PlanOutput).Plan
	in.Plan, in.ExpectedVersion = p.ID, 1
	in.Steps[0].State = "claimed_done"
	if _, err := m.planUpdate(ctx, in, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := m.planUpdate(ctx, in, nil); errorCode(err) != errs.Conflict {
		t.Fatalf("stale update = %v", err)
	}
	in.ExpectedVersion = 2
	in.State, in.Steps[0].State = "done", "done"
	good := string(ids.NewWork())
	f.works[good] = host.WorkRecord{ID: ids.WorkID(good), Principal: f.owner, Workspace: "ws_local", State: "succeeded"}
	for _, scenario := range []struct {
		name, evidence, workspace, state, principal string
		code                                        errs.Code
	}{
		{name: "missing", code: errs.Precondition},
		{name: "human_string", evidence: "human", code: errs.Precondition},
		{name: "failed", evidence: good, workspace: "ws_local", state: "failed", principal: f.owner, code: errs.Precondition},
		{name: "other_workspace", evidence: good, workspace: "ws_other", state: "succeeded", principal: f.owner, code: errs.Precondition},
		{name: "other_owner", evidence: good, workspace: "ws_local", state: "succeeded", principal: string(ids.NewPrincipal()), code: errs.PermissionDenied},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			in.Steps[0].Evidence = nil
			if scenario.evidence != "" {
				in.Steps[0].Evidence = &scenario.evidence
			}
			if scenario.evidence == good {
				f.works[good] = host.WorkRecord{ID: ids.WorkID(good), Principal: scenario.principal, Workspace: scenario.workspace, State: scenario.state}
			}
			if _, err := m.planUpdate(ctx, in, nil); errorCode(err) != scenario.code {
				t.Fatalf("evidence rejection = %v", err)
			}
			read, err := m.planGet(ctx, PlanGetInput{Plan: p.ID}, nil)
			if err != nil || read.(PlanOutput).Plan.Version != 2 || read.(PlanOutput).Plan.Steps[0].State != "claimed_done" {
				t.Fatalf("rejected evidence changed plan: %+v %v", read, err)
			}
		})
	}
	f.works[good] = host.WorkRecord{ID: ids.WorkID(good), Principal: f.owner, Workspace: "ws_local", State: "succeeded"}
	in.Steps[0].Evidence = &good
	result, err = m.planUpdate(ctx, in, nil)
	if err != nil || result.(PlanOutput).Plan.Version != 3 || result.(PlanOutput).Plan.State != "done" {
		t.Fatalf("verified completion: %+v %v", result, err)
	}
	if f.calls["workspace.status"] == 0 || f.calls["resources.get"] == 0 || f.calls["node.list"] != 0 || f.calls["work.status"] == 0 {
		t.Fatalf("facts did not traverse scoped host capabilities: %+v", f.calls)
	}
	f.active = false
	in.ExpectedVersion = 3
	if _, err := m.planUpdate(ctx, in, nil); errorCode(err) != errs.Precondition {
		t.Fatalf("ended session update = %v", err)
	}
	if _, err := m.planGet(ctx, PlanGetInput{Plan: p.ID}, nil); err != nil {
		t.Fatalf("historical plan unreadable: %v", err)
	}
	other := f.module(t, string(ids.NewPrincipal()))
	if _, err := other.planGet(ctx, PlanGetInput{Plan: p.ID}, nil); errorCode(err) != errs.PermissionDenied {
		t.Fatalf("other owner plan read = %v", err)
	}
	zero := provision(t, f.db, f.owner)
	if _, err := zero.planGet(ctx, PlanGetInput{Plan: p.ID}, nil); errorCode(err) != errs.Precondition {
		t.Fatalf("unwired session trusted = %v", err)
	}
	f.lifecycle = "ephemeral"
	if _, err := m.planGet(ctx, PlanGetInput{Plan: p.ID}, nil); errorCode(err) != errs.Precondition {
		t.Fatalf("ephemeral authority trusted = %v", err)
	}
}

func TestNoteAppendScopeAndMachineIdentity(t *testing.T) {
	ctx := context.Background()
	f := newCollabFixture(t)
	m := f.module(t, f.owner)
	var forged NoteAddInput
	if err := json.Unmarshal([]byte(`{"kind":"decision","scope":"personal","body":"原决定","machine":true,"created_by":"attacker"}`), &forged); err != nil {
		t.Fatal(err)
	}
	created, err := m.noteAdd(ctx, forged, nil)
	if err != nil {
		t.Fatal(err)
	}
	original := created.(NoteOutput).Note
	if original.CreatedBy != f.owner || original.Machine {
		t.Fatalf("forged identity accepted: %+v", original)
	}
	replacement, err := m.noteAdd(ctx, NoteAddInput{Kind: "decision", Scope: "personal", Body: "更新后的决定", Supersedes: original.ID}, nil)
	if err != nil || value(replacement.(NoteOutput).Note.Supersedes) != original.ID {
		t.Fatalf("supersedes append: %+v %v", replacement, err)
	}
	stored, err := m.loadNote(ctx, original.ID)
	if err != nil || stored.Body != "原决定" {
		t.Fatalf("original note overwritten: %+v %v", stored, err)
	}
	page, err := m.noteList(ctx, NoteListInput{Scope: "personal", Limit: 1}, nil)
	if err != nil || !page.(NoteListOutput).HasMore {
		t.Fatalf("first page: %+v %v", page, err)
	}
	last, err := m.noteList(ctx, NoteListInput{Scope: "personal", Limit: 1, Before: page.(NoteListOutput).NextCursor}, nil)
	if err != nil || len(last.(NoteListOutput).Notes) != 1 || last.(NoteListOutput).Notes[0].ID != original.ID || last.(NoteListOutput).HasMore {
		t.Fatalf("last page: %+v %v", last, err)
	}
	other := f.module(t, string(ids.NewPrincipal()))
	listed, err := other.noteList(ctx, NoteListInput{Scope: "personal", Limit: 50}, nil)
	if err != nil || len(listed.(NoteListOutput).Notes) != 0 {
		t.Fatalf("private notes leaked: %+v %v", listed, err)
	}
	if _, err := other.noteAdd(ctx, NoteAddInput{Kind: "finding", Scope: "personal", Body: "跨用户链接", Supersedes: original.ID}, nil); errorCode(err) != errs.PermissionDenied {
		t.Fatalf("private supersedes accepted: %v", err)
	}
	if _, err := m.noteAdd(ctx, NoteAddInput{Kind: "finding", Scope: "personal", Body: "缺失链接", Supersedes: string(ids.NewNote())}, nil); errorCode(err) != errs.NotFound {
		t.Fatalf("missing supersedes accepted: %v", err)
	}
	f.active = false
	for _, scope := range []struct{ scope, ref string }{{"workspace", "ws_local"}, {"work", string(ids.NewWork())}, {"session", f.session}} {
		if scope.scope == "work" {
			f.works[scope.ref] = host.WorkRecord{ID: ids.WorkID(scope.ref), Principal: f.owner, Workspace: "ws_local", State: "running"}
		}
		if _, err := m.noteAdd(ctx, NoteAddInput{Kind: "handoff", Scope: scope.scope, ScopeRef: scope.ref, Session: f.session, Body: "尚有任务未结束"}, nil); err != nil {
			t.Fatalf("append scope %s: %v", scope.scope, err)
		}
	}
	machine, err := m.AppendMachineHandoff(ctx, MachineHandoffArgs{Scope: "session", ScopeRef: f.session, Body: "当前组件尚未观测 Agent 退出"})
	if err != nil || !machine.Note.Machine || machine.Note.CreatedBy != f.owner || machine.Note.Kind != "handoff" {
		t.Fatalf("trusted machine method: %+v %v", machine, err)
	}
	zero := provision(t, f.db, f.owner)
	if _, err := zero.noteAdd(ctx, NoteAddInput{Kind: "finding", Scope: "session", ScopeRef: f.session, Body: "未经核实"}, nil); errorCode(err) != errs.Precondition {
		t.Fatalf("unverified session note accepted: %v", err)
	}
	f.authority = "node_remote"
	if _, err := m.noteAdd(ctx, NoteAddInput{Kind: "finding", Scope: "workspace", ScopeRef: "ws_local", Body: "远端写入"}, nil); errorCode(err) != errs.Precondition {
		t.Fatalf("remote authority note accepted: %v", err)
	}
}

func TestV1InboxUpgradePreservesDataAndRollsBack(t *testing.T) {
	for _, conflict := range []bool{false, true} {
		t.Run(map[bool]string{false: "upgrade", true: "rollback"}[conflict], func(t *testing.T) {
			ctx := context.Background()
			db := openTestDB(t, filepath.Join(t.TempDir(), "v1.db"))
			schema, err := migrations.ReadFile("migrations/0001_inbox.sql")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, string(schema)); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `CREATE TABLE p_inbox_schema_version(version INTEGER PRIMARY KEY CHECK(version>0)) STRICT; INSERT INTO p_inbox_schema_version VALUES(1)`); err != nil {
				t.Fatal(err)
			}
			owner := string(ids.NewPrincipal())
			old := string(ids.NewInboxMessage())
			if _, err := db.ExecContext(ctx, `INSERT INTO p_inbox_message(id,to_ref,from_ref,kind,body,created_at) VALUES(?,?,?,'decision_request','{"reason":"keep"}',1)`, old, owner, owner); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO p_inbox_receipt(message,recipient,processed_at) VALUES(?,?,123)`, old, owner); err != nil {
				t.Fatal(err)
			}
			if conflict {
				if _, err := db.ExecContext(ctx, `CREATE TABLE p_collab_note(id TEXT)`); err != nil {
					t.Fatal(err)
				}
			}
			m := &Module{}
			err = m.Provision(ctx, &testHost{store: testStore{db: db}, principal: owner})
			if conflict != (err != nil) {
				t.Fatalf("migration error: %v", err)
			}
			var version, processed int
			if err := db.QueryRowContext(ctx, `SELECT max(version) FROM p_inbox_schema_version`).Scan(&version); err != nil {
				t.Fatal(err)
			}
			if conflict && version != 1 || !conflict && version != schemaVersion {
				t.Fatalf("migration version = %d", version)
			}
			if err := db.QueryRowContext(ctx, `SELECT processed_at FROM p_inbox_receipt WHERE message=?`, old).Scan(&processed); err != nil || processed != 123 {
				t.Fatalf("receipt changed: %d %v", processed, err)
			}
			if conflict {
				var count int
				if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE name IN ('p_collab_plan','p_collab_step')`).Scan(&count); err != nil || count != 0 {
					t.Fatalf("partial v2 migration: %d %v", count, err)
				}
				return
			}
			listed, err := m.list(ctx, ListInput{Limit: 50, IncludeProcessed: true}, nil)
			if err != nil || len(listed.(ListOutput).Messages) != 1 || listed.(ListOutput).Messages[0].ID != old {
				t.Fatalf("inbox lost after upgrade: %+v %v", listed, err)
			}
		})
	}
}

type collabFixture struct {
	db        *sql.DB
	owner     string
	session   string
	active    bool
	lifecycle string
	authority string
	works     map[string]host.WorkRecord
	calls     map[string]int
}

func newCollabFixture(t *testing.T) *collabFixture {
	return &collabFixture{db: openTestDB(t, filepath.Join(t.TempDir(), "collab.db")), owner: string(ids.NewPrincipal()), session: string(ids.NewSession()), active: true, lifecycle: "long_term", authority: "node_local", works: map[string]host.WorkRecord{}, calls: map[string]int{}}
}

func (f *collabFixture) module(t *testing.T, principal string) *Module {
	t.Helper()
	m := NewWithSessionResolver(func(_ context.Context, session string) (SessionBinding, error) {
		if principal != f.owner {
			return SessionBinding{}, errs.New(errs.PermissionDenied, "session_owner_required", "Session 不属于当前用户")
		}
		if session != f.session {
			return SessionBinding{}, errs.New(errs.NotFound, "session_not_found", "Session 不存在")
		}
		return SessionBinding{Workspace: "ws_local", Active: f.active}, nil
	})
	h := &testHost{store: testStore{db: f.db}, principal: principal, call: func(_ context.Context, req op.Request) op.Result {
		f.calls[req.Name]++
		switch req.Name {
		case "workspace.status":
			return op.Result{Data: map[string]any{"workspace": map[string]any{"id": "ws_local", "authority_node": f.authority, "state": "active", "authority_state": "online"}}}
		case "work.status":
			var input struct {
				Work string `json:"work"`
			}
			if err := json.Unmarshal(req.Args, &input); err != nil {
				t.Fatal(err)
			}
			if record, ok := f.works[input.Work]; ok {
				return op.Result{Data: record}
			}
			return op.Result{Err: errs.New(errs.NotFound, "work_not_found", "任务不存在")}
		default:
			t.Fatalf("unexpected Host.Call %s", req.Name)
			return op.Result{}
		}
	}, resources: testResourceReader(func(_ context.Context, ref host.ResourceRef) (host.Resource, error) {
		f.calls["resources.get"]++
		if ref.Kind != "node" || ref.Workspace != "ws_local" || ref.ID != f.authority {
			t.Fatalf("authority resource scope: %+v", ref)
		}
		data, err := json.Marshal(host.NodeData{IsSelf: ref.ID == "node_local", State: "trusted", Lifecycle: f.lifecycle})
		return host.Resource{ID: ref.ID, Kind: ref.Kind, Data: data}, err
	})}
	if err := m.Provision(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	return m
}

type testResourceReader func(context.Context, host.ResourceRef) (host.Resource, error)

func (r testResourceReader) Get(ctx context.Context, ref host.ResourceRef) (host.Resource, error) {
	return r(ctx, ref)
}
