package registry_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/manifest"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/contract/roles/reviewer"
	"github.com/wqfc09/unimi/core/contract/roles/secret"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/dispatch"
	"github.com/wqfc09/unimi/core/core/obs"
	"github.com/wqfc09/unimi/core/core/registry"
	"github.com/wqfc09/unimi/core/core/store"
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

type fixture struct {
	m         manifest.Manifest
	h         host.Host
	provision func(host.Host) error
	close     func(context.Context) error
}

func newFixture(id string) *fixture {
	return &fixture{m: manifest.Manifest{ID: id, Version: "0.1.0", Contract: "1", Kind: manifest.Builtin}}
}
func (f *fixture) Manifest() manifest.Manifest { return f.m }
func (f *fixture) Provision(_ context.Context, h host.Host) error {
	f.h = h
	if f.provision != nil {
		return f.provision(h)
	}
	return nil
}
func (f *fixture) Capabilities() []host.Capability {
	return []host.Capability{{Name: "base", Ready: true}}
}
func (f *fixture) Close(ctx context.Context) error {
	if f.close != nil {
		return f.close(ctx)
	}
	return nil
}

type reviewerFixture struct{}

func (reviewerFixture) Info() reviewer.ReviewerInfo {
	return reviewer.ReviewerInfo{Name: "test", Tier: "deep"}
}
func (reviewerFixture) Review(context.Context, reviewer.ReviewRequest) (reviewer.Verdict, error) {
	return reviewer.Verdict{Decision: "abstain"}, nil
}
func provider(id string) *fixture {
	f := newFixture(id)
	f.m.Provides = map[string]manifest.Provision{reviewer.Role: {Version: "1", Multi: true}}
	f.provision = func(h host.Host) error { return h.ProvideRole(reviewer.Role, reviewerFixture{}) }
	return f
}
func def(name string) op.Def {
	return op.Def{Name: name, Summary: "测试操作", Risk: op.RiskRead, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisAlways, Handler: func(context.Context, any, host.WorkHandle) (any, error) { return "ok", nil }}
}
func code(err error) errs.Code {
	if err == nil {
		return ""
	}
	var standard *errs.Error
	if errors.As(err, &standard) {
		return standard.Code
	}
	return errs.Normalize(err).Code
}

func TestLoadRejectionsAndAtomicPublish(t *testing.T) {
	for _, test := range []struct {
		name    string
		prepare func() []host.Module
		reason  string
	}{
		{"contract", func() []host.Module { f := newFixture("bad"); f.m.Contract = "2"; return []host.Module{f} }, "contract_version_mismatch"},
		{"id", func() []host.Module { f := newFixture("Bad_ID"); return []host.Module{f} }, "invalid_manifest"},
		{"version", func() []host.Module { f := newFixture("bad"); f.m.Version = "1.0.0-01"; return []host.Module{f} }, "invalid_manifest"},
		{"duplicate-id", func() []host.Module { return []host.Module{newFixture("bad"), newFixture("bad")} }, "plugin_exists"},
		{"duplicate-op", func() []host.Module {
			f := newFixture("bad")
			f.m.Operations = []string{"bad.call", "bad.call"}
			return []host.Module{f}
		}, "duplicate_declaration"},
		{"required", func() []host.Module {
			f := newFixture("bad")
			f.m.Requires = map[string]string{reviewer.Role: "1"}
			return []host.Module{f}
		}, "required_role_missing"},
		{"version-mismatch", func() []host.Module {
			f := newFixture("bad")
			f.m.Requires = map[string]string{reviewer.Role: "2"}
			return []host.Module{provider("reviewer"), f}
		}, "required_role_missing"},
		{"cycle", func() []host.Module {
			a, b := provider("a"), provider("b")
			a.m.Requires = map[string]string{reviewer.Role: "1"}
			b.m.Requires = map[string]string{reviewer.Role: "1"}
			return []host.Module{a, b}
		}, "dependency_cycle"},
		{"ambiguous-single", func() []host.Module {
			a, b := provider("a"), provider("b")
			a.m.Provides[reviewer.Role] = manifest.Provision{Version: "1"}
			b.m.Provides[reviewer.Role] = manifest.Provision{Version: "1"}
			f := newFixture("bad")
			f.m.Requires = map[string]string{reviewer.Role: "1"}
			return []host.Module{a, b, f}
		}, "role_provider_ambiguous"},
		{"missing-operation", func() []host.Module {
			f := newFixture("bad")
			f.m.Operations = []string{"bad.call"}
			return []host.Module{f}
		}, "operation_declaration_mismatch"},
		{"wrong-interface", func() []host.Module {
			f := provider("bad")
			f.provision = func(h host.Host) error { return h.ProvideRole(reviewer.Role, struct{}{}) }
			return []host.Module{f}
		}, "role_interface_mismatch"},
		{"failed-provision", func() []host.Module {
			f := provider("bad")
			f.m.Operations = []string{"bad.call"}
			f.provision = func(h host.Host) error {
				if err := h.RegisterOp(def("bad.call")); err != nil {
					return err
				}
				if err := h.ProvideRole(reviewer.Role, reviewerFixture{}); err != nil {
					return err
				}
				return errs.New(errs.Unavailable, "fixture_failed", "测试初始化失败")
			}
			return []host.Module{f}
		}, "fixture_failed"},
		{"missing-work-reconciler", func() []host.Module {
			f := provider("bad")
			f.m.Operations = []string{"bad.first", "bad.second"}
			f.provision = func(h host.Host) error {
				if err := h.ProvideRole(reviewer.Role, reviewerFixture{}); err != nil {
					return err
				}
				if err := h.RegisterOp(def("bad.first")); err != nil {
					return err
				}
				long := def("bad.second")
				long.Mode = op.ModeWork
				return h.RegisterOp(long)
			}
			return []host.Module{f}
		}, "work_reconciler_required"},
		{"invalid-operation", func() []host.Module {
			f := newFixture("bad")
			f.m.Operations = []string{"bad.first", "bad.second"}
			f.provision = func(h host.Host) error {
				if err := h.RegisterOp(def("bad.first")); err != nil {
					return err
				}
				invalid := def("bad.second")
				invalid.Handler = nil
				return h.RegisterOp(invalid)
			}
			return []host.Module{f}
		}, "invalid_operation"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, _, d, r := runtime(t, registry.Options{})
			err := r.Load(ctx, test.prepare()...)
			var standard *errs.Error
			if err == nil || !errors.As(err, &standard) || standard.Reason != test.reason {
				t.Fatalf("want %s got %v (%+v)", test.reason, err, standard)
			}
			for _, name := range []string{"bad.call", "bad.first", "bad.second"} {
				if result := d.Call(ctx, op.Request{Name: name}); result.Err == nil || result.Err.Code != errs.NotFound {
					t.Fatalf("partial operation published: %s %+v", name, result)
				}
			}
			if _, ok := r.Capabilities()["bad"]; ok {
				t.Fatal("failed module published")
			}
		})
	}
}

func TestValidateManifestsUsesLoadDependencyPlan(t *testing.T) {
	consumer := manifest.Manifest{ID: "magpie", Version: "0.1.0", Contract: manifest.ContractMajor, Kind: manifest.Builtin,
		Requires: map[string]string{secret.Role: secret.Version}}
	if err := registry.ValidateManifests([]manifest.Manifest{consumer}, nil); errs.Normalize(err).Reason != "required_role_missing" {
		t.Fatalf("missing required provider was not rejected by the load plan: %v", err)
	}
	provider := manifest.Manifest{ID: "keynode", Version: "0.1.0", Contract: manifest.ContractMajor, Kind: manifest.Builtin,
		Provides: map[string]manifest.Provision{secret.Role: {Version: secret.Version}}}
	if err := registry.ValidateManifests([]manifest.Manifest{consumer, provider}, nil); err != nil {
		t.Fatalf("matching provider rejected by the load plan: %v", err)
	}
}

func TestValidateManifestsChecksPluginMetadata(t *testing.T) {
	base := manifest.Manifest{ID: "files", Version: "0.1.0", Contract: manifest.ContractMajor, Kind: manifest.Builtin, Category: manifest.CategoryStorage, Tier: manifest.TierL2}
	if err := registry.ValidateManifests([]manifest.Manifest{base}, nil); err != nil {
		t.Fatalf("valid plugin metadata rejected: %v", err)
	}
	bad := base
	bad.Category = manifest.PluginCategory("unknown")
	if err := registry.ValidateManifests([]manifest.Manifest{bad}, nil); err == nil {
		t.Fatal("unknown plugin category accepted")
	}
	bad = base
	bad.Tier = manifest.TierTest
	if err := registry.ValidateManifests([]manifest.Manifest{bad}, nil); err == nil {
		t.Fatal("test tier without test category accepted")
	}
}

func TestScopedHostOptionalAndShutdown(t *testing.T) {
	ctx, s, d, r := runtime(t, registry.Options{RoleProviders: map[string]string{reviewer.Role: "reviewer-b"}, Config: map[string]json.RawMessage{"client": json.RawMessage(`{"label":"configured"}`)}})
	client := newFixture("client")
	client.m.Requires = map[string]string{reviewer.Role: "1"}
	client.m.Optional = map[string]string{"snapshot.store": "1"}
	client.m.Events = []string{"client.changed"}
	client.m.Operations = []string{"client.call"}
	var closeOrder []string
	client.close = func(context.Context) error { closeOrder = append(closeOrder, "client"); return nil }
	client.provision = func(h host.Host) error {
		if _, err := h.Role(reviewer.Role); err != nil {
			return err
		}
		return h.RegisterOp(def("client.call"))
	}
	a, b := provider("reviewer-a"), provider("reviewer-b")
	a.close = func(context.Context) error { closeOrder = append(closeOrder, "reviewer-a"); return nil }
	b.close = func(context.Context) error { closeOrder = append(closeOrder, "reviewer-b"); return nil }
	if err := r.Load(ctx, client, b, a); err != nil {
		t.Fatal(err)
	}
	if _, err := client.h.Role("secret.backend"); code(err) != errs.PermissionDenied {
		t.Fatalf("role scope: %v", err)
	}
	refs, err := client.h.Roles(reviewer.Role)
	if err != nil || len(refs) != 2 {
		t.Fatalf("roles: %+v %v", refs, err)
	}
	var configuration struct {
		Label string `json:"label"`
	}
	if err := client.h.Config(&configuration); err != nil || configuration.Label != "configured" {
		t.Fatalf("config: %+v %v", configuration, err)
	}
	if _, err := client.h.Lease(ctx, "ws_test", time.Second); code(err) != errs.Unavailable {
		t.Fatalf("lease unavailable: %v", err)
	}
	if err := client.h.Events().Emit(ctx, event.Event{Type: "client.undeclared", Resource: "ws_test", Data: json.RawMessage(`{}`)}); code(err) != errs.PermissionDenied {
		t.Fatalf("event scope: %v", err)
	}
	if err := client.h.Store().Tx(ctx, func(tx host.Tx) error {
		if _, ok := tx.(interface{ Commit() error }); ok {
			t.Fatal("plugin can commit host transaction")
		}
		if _, err := tx.ExecContext(ctx, `CREATE TABLE p_client_test(id TEXT PRIMARY KEY) STRICT; INSERT INTO p_client_test VALUES ('row')`); err != nil {
			return err
		}
		if err := tx.Emit(ctx, event.Event{Type: "client.changed", Resource: "ws_test", Data: json.RawMessage(`{}`)}); err != nil {
			return err
		}
		return errors.New("rollback fixture")
	}); err == nil {
		t.Fatal("expected rollback")
	}
	var count int
	if err := s.DB().QueryRowContext(ctx, `SELECT count(*) FROM outbox`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("transaction event escaped rollback: %d %v", count, err)
	}
	var state string
	if err := s.DB().QueryRowContext(ctx, `SELECT state FROM plugin WHERE id='client'`).Scan(&state); err != nil || state != "degraded" {
		t.Fatalf("optional state=%s err=%v", state, err)
	}
	caps := r.Capabilities()["client"]
	if len(caps) != 2 || !caps[0].Ready || caps[1].Ready {
		t.Fatalf("optional degraded unrelated capability: %+v", caps)
	}
	if err := r.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if strings.Join(closeOrder, ",") != "client,reviewer-b,reviewer-a" {
		t.Fatalf("close order %v", closeOrder)
	}
	if result := d.Call(ctx, op.Request{Name: "client.call"}); result.Err == nil || result.Err.Code != errs.NotFound {
		t.Fatalf("closed operation remained published: %+v", result)
	}
	if err := r.Close(ctx); err != nil {
		t.Fatal(err)
	}
	t.Run("bounded-close", func(t *testing.T) {
		ctx, _, _, r := runtime(t, registry.Options{})
		f := newFixture("slow")
		release := make(chan struct{})
		defer close(release)
		f.close = func(context.Context) error { <-release; return nil }
		if err := r.Load(ctx, f); err != nil {
			t.Fatal(err)
		}
		short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		defer cancel()
		started := time.Now()
		if err := r.Close(short); code(err) != errs.Timeout {
			t.Fatalf("close timeout: %v", err)
		}
		if elapsed := time.Since(started); elapsed > time.Second {
			t.Fatalf("close exceeded caller bound: %s", elapsed)
		}
	})
}

func TestCloseReleasesModuleWhenPersistenceFails(t *testing.T) {
	ctx, s, d, r := runtime(t, registry.Options{})
	f := newFixture("cleanup")
	f.m.Operations = []string{"cleanup.call"}
	f.provision = func(h host.Host) error { return h.RegisterOp(def("cleanup.call")) }
	closed := 0
	f.close = func(context.Context) error { closed++; return nil }
	if err := r.Load(ctx, f); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(ctx); err == nil || !strings.Contains(err.Error(), "database is closed") {
		t.Fatalf("persistence failure was not returned: %v", err)
	}
	if closed != 1 {
		t.Fatalf("module.Close calls=%d", closed)
	}
	if len(r.Capabilities()) != 0 {
		t.Fatal("closed module remained published")
	}
	if err := d.Register("replacement", def("cleanup.call")); err != nil {
		t.Fatalf("operation remained published: %v", err)
	}
	if err := r.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if closed != 1 {
		t.Fatalf("closed module released again: %d", closed)
	}
}
