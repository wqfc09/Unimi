package dispatch_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/envelope"
	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/dispatch"
	"github.com/wqfc09/unimi/core/core/work"
)

func TestNodeOperationIdentityAndDuplicate(t *testing.T) {
	d, s, rec, local := setup(t)
	var calls atomic.Int32
	if err := d.Register("test", definition("test.write", op.RiskWrite, func(context.Context, any, host.WorkHandle) (any, error) { calls.Add(1); return "written", nil })); err != nil {
		t.Fatal(err)
	}
	d.BindPrepare(func(_ context.Context, _ op.Def, args any) (dispatch.Prepared, error) {
		return dispatch.Prepared{Args: args, Workspace: "ws_test", Resources: []string{"ws_test"}}, nil
	})
	id, parent := ids.NewOp(), ids.NewOp()
	req := op.Request{Name: "test.write"}
	if r := d.CallFromNode(local, id, parent, req); r.Err == nil {
		t.Fatal("local caller accepted by node entry")
	}
	peer := authz.WithPrincipal(context.Background(), authz.Principal{ID: "prn_test", ViaNode: "node_peer", Access: authz.Access{Owner: true}})
	var wg sync.WaitGroup
	results := make(chan op.Result, 4)
	for range 4 {
		wg.Add(1)
		go func() { defer wg.Done(); results <- d.CallFromNode(peer, id, parent, req) }()
	}
	wg.Wait()
	close(results)
	succeeded := 0
	for r := range results {
		if r.Op != id {
			t.Fatal("operation ID changed")
		}
		if r.Err == nil {
			succeeded++
		} else if r.Err.Reason != "operation_already_received" {
			t.Fatal(r.Err)
		}
	}
	if calls.Load() != 1 || succeeded != 1 {
		t.Fatalf("side effect ran %d times, successes=%d", calls.Load(), succeeded)
	}
	var entry, target string
	if err := s.DB().QueryRow(`SELECT entry,target FROM op_log WHERE id=?`, id).Scan(&entry, &target); err != nil || entry != "node" || target != "ws_test" {
		t.Fatalf("lost node scope: %s %s %v", entry, target, err)
	}
	facts, err := rec.Trace(peer, id)
	if err != nil || len(facts) != 1 || facts[0].Parent != string(parent) || facts[0].EndedAt == nil {
		t.Fatalf("bad recorded operation: %+v %v", facts, err)
	}
	other := authz.WithPrincipal(peer, authz.Principal{ID: "prn_other", ViaNode: "node_peer", Access: authz.Access{Owner: true}})
	if r := d.CallFromNode(other, id, parent, req); r.Err == nil || r.Err.Code != errs.PermissionDenied {
		t.Fatalf("operation rebound to another identity: %+v", r)
	}
}

func TestRemoteParentDoesNotGrantInternalAccess(t *testing.T) {
	d, _, _, ctx := setup(t)
	def := definition("test.internal", op.RiskRead, func(context.Context, any, host.WorkHandle) (any, error) {
		t.Fatal("remote entered internal handler")
		return nil, nil
	})
	def.Visibility = op.VisInternal
	if err := d.Register("test", def); err != nil {
		t.Fatal(err)
	}
	ctx = authz.WithPrincipal(ctx, authz.Principal{ID: "prn_test", ViaNode: "node_peer", Access: authz.Access{Owner: true}})
	r := d.CallFromNode(ctx, ids.NewOp(), ids.NewOp(), op.Request{Name: def.Name})
	if r.Err == nil || r.Err.Reason != "internal_operation" {
		t.Fatalf("remote parent granted internal access: %+v", r)
	}
}

func TestRemoteNodeAllowsOnlySyncInternalOperations(t *testing.T) {
	d, _, _, ctx := setup(t)
	called := false
	if err := d.Register("sync", op.Def{
		Name:        envelope.SyncPull,
		Summary:     "节点同步补拉",
		Risk:        op.RiskRead,
		Mode:        op.ModeSync,
		Idempotency: op.IdemNatural,
		Visibility:  op.VisInternal,
		Handler: func(context.Context, any, host.WorkHandle) (any, error) {
			called = true
			return "sync-ok", nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := d.Register("snapshots", op.Def{
		Name:        envelope.SnapshotFetch,
		Summary:     "节点快照取件",
		Risk:        op.RiskWrite,
		Mode:        op.ModeSync,
		Idempotency: op.IdemNatural,
		Visibility:  op.VisInternal,
		Handler: func(context.Context, any, host.WorkHandle) (any, error) {
			return "snapshot-ok", nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := d.Register("sync", op.Def{
		Name:        "sync.private",
		Summary:     "测试内部操作",
		Risk:        op.RiskRead,
		Mode:        op.ModeSync,
		Idempotency: op.IdemNatural,
		Visibility:  op.VisInternal,
		Handler: func(context.Context, any, host.WorkHandle) (any, error) {
			t.Fatal("arbitrary internal operation reached handler")
			return nil, nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	peer := authz.WithPrincipal(ctx, authz.Principal{ID: "prn_test", ViaNode: "node_peer", Access: authz.Access{Owner: true}})
	result := d.CallFromNode(peer, ids.NewOp(), ids.NewOp(), op.Request{Name: envelope.SyncPull})
	if result.Err != nil || result.Data != "sync-ok" || !called {
		t.Fatalf("node sync operation was not allowed: %+v", result)
	}
	snapshot := d.CallFromNode(peer, ids.NewOp(), ids.NewOp(), op.Request{Name: envelope.SnapshotFetch})
	if snapshot.Err != nil || snapshot.Data != "snapshot-ok" {
		t.Fatalf("node snapshot fetch operation was not allowed: %+v", snapshot)
	}
	denied := d.CallFromNode(peer, ids.NewOp(), ids.NewOp(), op.Request{Name: "sync.private"})
	if denied.Err == nil || denied.Err.Reason != "internal_operation" {
		t.Fatalf("arbitrary internal operation was allowed: %+v", denied)
	}
}

func TestTokenWorkReplaySharesAuthorizedPrincipal(t *testing.T) {
	d, state, _, ctx := setup(t)
	manager := work.New(state)
	d.BindWork(manager)
	d.BindPrepare(func(_ context.Context, _ op.Def, args any) (dispatch.Prepared, error) {
		return dispatch.Prepared{Args: args, Workspace: "ws_fixture", Resources: []string{"ws_fixture"}}, nil
	})
	var calls atomic.Int32
	def := definition("fixture.client_work", op.RiskWrite, func(context.Context, any, host.WorkHandle) (any, error) { calls.Add(1); return "done", nil })
	def.Mode, def.Idempotency = op.ModeWork, op.IdemKeyed
	if err := d.Register("fixture", def); err != nil {
		t.Fatal(err)
	}
	a := authz.WithPrincipal(ctx, authz.Principal{ID: "prn_same", Client: "cli_a", TokenHash: "fixture-hash-a", Access: authz.Access{Owner: true}})
	b := authz.WithPrincipal(ctx, authz.Principal{ID: "prn_same", Client: "cli_b", TokenHash: "fixture-hash-b", Access: authz.Access{Owner: true}})
	req := op.Request{Name: def.Name, IdempotencyKey: "same-principal-key"}
	first := d.Call(a, req)
	if first.Err != nil {
		t.Fatal(first.Err)
	}
	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if result, err := manager.Wait(wait, first.Data.(op.WorkResult).Work); err != nil || result.Err != nil {
		t.Fatalf("first work: %+v %v", result, err)
	}
	if replay := d.Call(b, req); replay.Err != nil || replay.Op != first.Op {
		t.Fatalf("authorized same-principal client did not share original work: %+v", replay)
	}
	if replay := d.Call(a, req); replay.Err != nil || replay.Op != first.Op {
		t.Fatalf("same client replay: %+v", replay)
	}
	if calls.Load() != 1 {
		t.Fatal("idempotent worker repeated")
	}
}
