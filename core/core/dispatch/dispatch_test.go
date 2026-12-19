package dispatch_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/dispatch"
	"github.com/wqfc09/unimi/core/core/obs"
	"github.com/wqfc09/unimi/core/core/store"
	"github.com/wqfc09/unimi/core/core/work"
)

func setup(t *testing.T) (*dispatch.Dispatcher, *store.Store, *obs.Recorder, context.Context) {
	t.Helper()
	ctx := context.Background()
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"), "node_test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	logger := slog.New(slog.NewJSONHandler(&bytes.Buffer{}, nil))
	r := obs.New(s.DB(), logger)
	return dispatch.New(s.DB(), r, "node_test", authz.LocalPolicy{}), s, r, authz.WithPrincipal(ctx, authz.Principal{ID: "prn_test", Access: authz.Access{Owner: true}})
}
func definition(name string, risk op.Risk, handler op.Handler) op.Def {
	return op.Def{Name: name, Summary: name, Risk: risk, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Handler: handler}
}

func TestCallTraceAndErrors(t *testing.T) {
	d, _, rec, ctx := setup(t)
	if err := d.Register("echo", definition("echo.leaf", op.RiskRead, func(context.Context, any, host.WorkHandle) (any, error) {
		return nil, errors.New("private-example-value")
	})); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"echo.middle", "echo.root"} {
		next := "echo.leaf"
		if name == "echo.root" {
			next = "echo.middle"
		}
		if err := d.Register("echo", definition(name, op.RiskRead, func(c context.Context, _ any, _ host.WorkHandle) (any, error) {
			r := d.Call(c, op.Request{Name: next})
			return r.Data, r.Err
		})); err != nil {
			t.Fatal(err)
		}
	}
	result := d.Call(ctx, op.Request{Name: "echo.root"})
	if result.Err == nil || result.Err.Code != errs.Internal {
		t.Fatalf("result=%+v", result)
	}
	b, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(b, []byte("private-example-value")) {
		t.Fatal("internal cause escaped into result")
	}
	trace, err := rec.Trace(ctx, result.Op)
	if err != nil {
		t.Fatal(err)
	}
	if len(trace) != 3 {
		t.Fatalf("trace=%+v", trace)
	}
	parents := map[string]string{}
	for _, e := range trace {
		parents[e.ID] = e.Parent
		if e.EndedAt == nil || e.Code != "internal" {
			t.Fatalf("unfinished/errorless entry: %+v", e)
		}
	}
	leaves := 0
	for id, parent := range parents {
		if id == string(result.Op) {
			if parent != "" {
				t.Fatal("root has parent")
			}
		} else if _, ok := parents[parent]; !ok {
			t.Fatal("child parent missing")
		} else {
			leaves++
		}
	}
	if leaves != 2 {
		t.Fatal("incorrect nested trace")
	}
}

func TestDeniedAndUnavailableAuditDoNotExecute(t *testing.T) {
	d, s, _, ctx := setup(t)
	calls := 0
	if err := d.Register("echo", definition("echo.write", op.RiskWrite, func(context.Context, any, host.WorkHandle) (any, error) { calls++; return "done", nil })); err != nil {
		t.Fatal(err)
	}
	readOnly := authz.WithPrincipal(ctx, authz.Principal{ID: "prn_read", Access: authz.Access{Owner: true, ReadOnly: true}})
	result := d.Call(readOnly, op.Request{Name: "echo.write"})
	if result.Err == nil || result.Err.Code != errs.PermissionDenied || calls != 0 {
		t.Fatalf("denial=%+v calls=%d", result, calls)
	}
	var count int
	if err := s.DB().QueryRowContext(ctx, `SELECT count(*) FROM audit WHERE decision='denied'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("audit count=%d err=%v", count, err)
	}
	if _, err := s.DB().ExecContext(ctx, `DROP TABLE audit`); err != nil {
		t.Fatal(err)
	}
	result = d.Call(ctx, op.Request{Name: "echo.write"})
	if result.Err == nil || result.Err.Reason != "audit_unavailable" || calls != 0 {
		t.Fatalf("missing audit=%+v calls=%d", result, calls)
	}
}

type policyFunc func(context.Context, authz.Request) error

func (f policyFunc) Check(ctx context.Context, request authz.Request) error { return f(ctx, request) }

func TestPolicyReceivesIdentityAndResourcesWithPerUserIdempotency(t *testing.T) {
	_, state, recorder, ctx := setup(t)
	policy := policyFunc(func(ctx context.Context, request authz.Request) error {
		if err := (authz.LocalPolicy{}).Check(ctx, request); err != nil {
			return err
		}
		if request.Node != "node_test" || request.Operation != "example.write" || len(request.Resources) != 1 {
			t.Fatalf("incomplete authorization request: %+v", request)
		}
		if request.Resources[0] != "ws_"+authz.Identity(ctx).ID {
			return errs.New(errs.PermissionDenied, "workspace_denied", "没有该工作区权限")
		}
		return nil
	})
	d := dispatch.New(state.DB(), recorder, "node_test", policy)
	d.BindWork(work.New(state))
	type input struct {
		Workspace string `json:"workspace" min:"1"`
	}
	calls := 0
	def := definition("example.write", op.RiskWrite, func(ctx context.Context, _ any, _ host.WorkHandle) (any, error) {
		calls++
		return authz.Identity(ctx).ID, nil
	})
	def.Input = input{}
	def.Resource = func(args any) []string { return []string{args.(input).Workspace} }
	def.Idempotency = op.IdemKeyed
	if err := d.Register("example", def); err != nil {
		t.Fatal(err)
	}
	for _, user := range []string{"prn_alice", "prn_bob"} {
		caller := authz.WithPrincipal(ctx, authz.Principal{ID: user, Access: authz.Access{Owner: true}})
		args, err := json.Marshal(input{Workspace: "ws_" + user})
		if err != nil {
			t.Fatal(err)
		}
		request := op.Request{Name: def.Name, Args: args, IdempotencyKey: "same-key"}
		first := d.Call(caller, request)
		retry := d.Call(caller, request)
		if first.Err != nil || retry.Err != nil || first.Data != user || retry.Data != user || first.Op != retry.Op {
			t.Fatalf("user=%s first=%+v retry=%+v", user, first, retry)
		}
		request.Args = json.RawMessage(`{"workspace":"ws_someone_else"}`)
		denied := d.Call(caller, request)
		if denied.Err == nil || denied.Err.Reason != "workspace_denied" {
			t.Fatalf("replay bypassed resource policy: %+v", denied)
		}
		var audited int
		if err := state.DB().QueryRowContext(ctx, `SELECT count(*) FROM audit WHERE principal=? AND decision='denied'`, user).Scan(&audited); err != nil || audited != 1 {
			t.Fatalf("user=%s denied audit=%d err=%v", user, audited, err)
		}
	}
	if calls != 2 {
		t.Fatalf("executions=%d, want one per user", calls)
	}
}

type echoInput struct {
	Optional *int   `json:"optional,omitempty" min:"0"`
	Text     string `json:"text" min:"1"`
	Count    int    `json:"count,omitempty" min:"1" max:"3" default:"2"`
}

func TestInputValidation(t *testing.T) {
	d, _, _, ctx := setup(t)
	calls := 0
	def := definition("echo.input", op.RiskRead, func(_ context.Context, args any, _ host.WorkHandle) (any, error) {
		calls++
		return args.(echoInput), nil
	})
	def.Input = echoInput{}
	if err := d.Register("echo", def); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{`{}`, `{"text":null}`, `{"text":""}`, `{"text":"x","count":4}`, `[]`, string([]byte{123, 34, 116, 101, 120, 116, 34, 58, 34, 255, 34, 125})} {
		r := d.Call(ctx, op.Request{Name: def.Name, Args: json.RawMessage(raw)})
		if r.Err == nil || r.Err.Code != errs.InvalidInput {
			t.Fatalf("input %s: %+v", raw, r)
		}
	}
	if calls != 0 {
		t.Fatal("invalid request reached handler")
	}
	r := d.Call(ctx, op.Request{Name: def.Name, Args: json.RawMessage(`{"text":"ok","future_field":true,"optional":null}`)})
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	got := r.Data.(echoInput)
	if got.Count != 2 || got.Text != "ok" {
		t.Fatalf("default/forward compatibility: %+v", got)
	}
}

func TestWorkIdempotencyAndAsynchronousTrace(t *testing.T) {
	d, s, rec, owner := setup(t)
	manager := work.New(s)
	d.BindWork(manager)
	var calls atomic.Int32
	started := make(chan struct{})
	def := definition("echo.work", op.RiskExec, func(ctx context.Context, _ any, h host.WorkHandle) (any, error) {
		calls.Add(1)
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	def.Mode = op.ModeWork
	def.Idempotency = op.IdemKeyed
	if err := d.Register("echo", def); err != nil {
		t.Fatal(err)
	}
	request, cancel := context.WithCancel(owner)
	defer cancel()
	first := d.Call(request, op.Request{Name: def.Name, IdempotencyKey: "one-work"})
	if first.Err != nil {
		t.Fatal(first.Err)
	}
	id := first.Data.(op.WorkResult).Work
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not start")
	}
	second := d.Call(owner, op.Request{Name: def.Name, IdempotencyKey: "one-work"})
	if second.Err != nil || second.Op != first.Op {
		t.Fatalf("replay=%+v", second)
	}
	cancel()
	record, err := manager.Get(owner, id)
	if err != nil {
		t.Fatal(err)
	}
	if record.State != "running" {
		t.Fatalf("request cancellation stopped work: %s", record.State)
	}
	trace, err := rec.Trace(owner, first.Op)
	if err != nil {
		t.Fatal(err)
	}
	if trace[0].EndedAt != nil || trace[0].Work != string(id) {
		t.Fatalf("prematurely ended: %+v", trace)
	}
	if err := manager.RequestCancel(owner, id); err != nil {
		t.Fatal(err)
	}
	wait, stop := context.WithTimeout(owner, 5*time.Second)
	defer stop()
	final, err := manager.Wait(wait, id)
	if err != nil {
		t.Fatal(err)
	}
	if final.Err == nil || final.Err.Code != errs.Cancelled {
		t.Fatalf("final=%+v", final)
	}
	trace, err = rec.Trace(owner, first.Op)
	if err != nil {
		t.Fatal(err)
	}
	if trace[0].EndedAt == nil || trace[0].Code != "cancelled" {
		t.Fatalf("unfinished trace: %+v", trace)
	}
	if calls.Load() != 1 {
		t.Fatalf("duplicate execution: %d", calls.Load())
	}
}
