package integration_test

import (
	"context"
	"encoding/json"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/dispatch"
	"github.com/wqfc09/unimi/core/core/obs"
	"github.com/wqfc09/unimi/core/core/registry"
	"github.com/wqfc09/unimi/core/core/store"
	"github.com/wqfc09/unimi/core/core/work"
	"github.com/wqfc09/unimi/plugins/testing-echo"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"
)

func runtime(t *testing.T, options registry.Options) (context.Context, *store.Store, *dispatch.Dispatcher, *registry.Registry) {
	t.Helper()
	ctx := authz.WithPrincipal(context.Background(), authz.Principal{ID: "prn_test", Access: authz.Access{Owner: true}})
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "unimi.db"), "node_test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	d := dispatch.New(s.DB(), obs.New(s.DB(), slog.New(slog.NewJSONHandler(io.Discard, nil))), "node_test", authz.LocalPolicy{})
	r := registry.New(s, d, options)
	return ctx, s, d, r
}

func TestEchoRealChain(t *testing.T) {
	ctx, s, d, r := runtime(t, registry.Options{})
	manager := work.New(s)
	d.BindWork(manager)
	if err := r.Load(ctx, &echo.Module{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := r.Close(ctx); err != nil {
			t.Error(err)
		}
	})
	result := d.Call(ctx, op.Request{Name: "echo.sync", Args: json.RawMessage(`{"message":"hello","child":true}`)})
	if result.Err != nil {
		t.Fatal(result.Err)
	}
	if result.Data.(echo.Output).Message != "hello" {
		t.Fatalf("echo output: %+v", result.Data)
	}
	var parent, name string
	if err := s.DB().QueryRowContext(ctx, `SELECT parent,name FROM op_log WHERE parent=?`, result.Op).Scan(&parent, &name); err != nil {
		t.Fatal(err)
	}
	if parent != string(result.Op) || name != "echo.child" {
		t.Fatalf("child trace parent=%s name=%s", parent, name)
	}
	events, err := s.Pending(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Type != "echo.responded" || events[0].Op != result.Op {
		t.Fatalf("event provenance: %+v", events)
	}
	request := op.Request{Name: "echo.work", Args: json.RawMessage(`{"message":"work"}`), IdempotencyKey: "echo-work"}
	started := d.Call(ctx, request)
	if started.Err != nil {
		t.Fatal(started.Err)
	}
	id := started.Data.(op.WorkResult).Work
	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	finished, err := manager.Wait(wait, id)
	if err != nil || finished.Err != nil {
		t.Fatalf("work result: %+v %v", finished, err)
	}
	again := d.Call(ctx, request)
	if again.Err != nil || again.Op != started.Op {
		t.Fatalf("idempotent result: %+v", again)
	}
	var attempts int
	if err := s.DB().QueryRowContext(ctx, `SELECT count(*) FROM work_attempt WHERE work=? AND state='succeeded'`, id).Scan(&attempts); err != nil {
		t.Fatal(err)
	}
	if attempts != 1 {
		t.Fatalf("attempt count=%d", attempts)
	}
}
