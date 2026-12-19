package agent

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/roles/runtime"
	runtimefake "github.com/wqfc09/unimi/plugins/testing-runtime-fake"
)

func TestReconcileDoesNotTreatIncompleteCompletionReceiptAsSuccess(t *testing.T) {
	ctx := context.Background()
	f, _ := runtimefake.New(runtimefake.Script{Scenarios: []runtimefake.Scenario{{Kind: "normal", Text: "fixture"}}})
	db, _, m, thread := fixture(t, f)
	completed := now()
	if _, err := db.Exec(`UPDATE p_agent_thread SET state='ended',completed_at=?,ended_at=? WHERE id=?`, completed, completed, thread); err != nil {
		t.Fatal(err)
	}
	// Simulate a crash after the thread row was marked ended but before the
	// handoff note/cleanup receipt became durable.
	if _, err := db.Exec(`INSERT INTO p_agent_completion(thread,plan,plan_version,handoff,work,requested_at) VALUES(?,?,?,?,?,?)`, thread, "pl_fixture", 1, "交接尚未落库", "wrk_complete", completed); err != nil {
		t.Fatal(err)
	}
	intent, err := json.Marshal(map[string]string{"thread": thread, "workspace": "ws_fixture"})
	if err != nil {
		t.Fatal(err)
	}
	observations, err := m.Reconcile(ctx, []host.WorkRecord{{ID: "wrk_complete", Name: "agent.thread.complete", Attempts: []host.AttemptRecord{{Work: "wrk_complete", Kind: "agent.complete", Intent: intent}}}})
	if err != nil || len(observations) != 1 || reason(observations[0].Err) != "completion_record_incomplete" {
		t.Fatalf("incomplete completion receipt was not surfaced: observations=%+v err=%v", observations, err)
	}
}

func TestCompletingCannotBeResumedOrReactivatedByLateEvents(t *testing.T) {
	ctx := context.Background()
	f, _ := runtimefake.New(runtimefake.Script{Scenarios: []runtimefake.Scenario{{Kind: "normal", Text: "fixture"}}})
	db, h, m, thread := fixture(t, f)
	ref, err := m.ref(ctx, thread)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE p_agent_thread SET state='completing' WHERE id=?`, thread); err != nil {
		t.Fatal(err)
	}
	h.runtime = nil
	observations, err := m.Reconcile(ctx, []host.WorkRecord{{ID: "wrk_fixture"}})
	if err != nil || len(observations) != 1 || reason(observations[0].Err) != "agent_cleanup_pending" {
		t.Fatal("cleanup entered runtime recovery", err, observations)
	}
	for _, state := range []string{"idle", "running", "ended", "broken"} {
		if err := m.apply(ctx, thread, ref, runtime.Event{Type: runtime.ThreadUpdated, Thread: ref, Cursor: "late-" + state, State: state}); err != nil {
			t.Fatal(err)
		}
		var actual string
		if err := db.QueryRow(`SELECT state FROM p_agent_thread WHERE id=?`, thread).Scan(&actual); err != nil || actual != "completing" {
			t.Fatal("late event changed cleanup state", actual, err)
		}
	}
}

func TestRuntimeSessionExitCannotDeclareAgentComplete(t *testing.T) {
	ctx := context.Background()
	f, _ := runtimefake.New(runtimefake.Script{Scenarios: []runtimefake.Scenario{{Kind: "normal", Text: "fixture"}}})
	db, _, m, thread := fixture(t, f)
	ref, err := m.ref(ctx, thread)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.apply(ctx, thread, ref, runtime.Event{Type: runtime.ThreadUpdated, Thread: ref, Cursor: "unexpected-end", State: "ended"}); err != nil {
		t.Fatal(err)
	}
	var state string
	var completed, ended any
	if err := db.QueryRow(`SELECT state,completed_at,ended_at FROM p_agent_thread WHERE id=?`, thread).Scan(&state, &completed, &ended); err != nil {
		t.Fatal(err)
	}
	if state != "broken" || completed != nil || ended != nil {
		t.Fatal("backend exit reported successful Agent completion", state, completed, ended)
	}
}
