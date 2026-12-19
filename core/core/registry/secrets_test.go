package registry_test

import (
	"context"
	"testing"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/manifest"
	"github.com/wqfc09/unimi/core/contract/roles/secret"
	"github.com/wqfc09/unimi/core/core/registry"
)

type secretFixture struct{ gets int }

func (s *secretFixture) Get(context.Context, string) ([]byte, error) {
	s.gets++
	return []byte("fixture-only-value"), nil
}
func (*secretFixture) Set(context.Context, string, []byte) error { panic("unexpected Set") }
func (*secretFixture) Delete(context.Context, string) error      { panic("unexpected Delete") }
func (*secretFixture) List(context.Context, string) ([]string, error) {
	panic("unexpected List")
}

func secretProvider(id string, backend *secretFixture) *fixture {
	f := newFixture(id)
	f.m.Provides = map[string]manifest.Provision{secret.Role: {Version: "1"}}
	f.provision = func(h host.Host) error { return h.ProvideRole(secret.Role, backend) }
	return f
}

func secretClient() *fixture {
	f := newFixture("secret-client")
	f.m.Optional = map[string]string{secret.Role: "1"}
	f.m.SecretRefs = []string{"secret://test/token"}
	return f
}

func TestSecretsWhitelistAndSelectedBackend(t *testing.T) {
	ctx, _, _, r := runtime(t, registry.Options{RoleProviders: map[string]string{secret.Role: "secret-b"}})
	a, b := &secretFixture{}, &secretFixture{}
	client := secretClient()
	if err := r.Load(ctx, secretProvider("secret-a", a), secretProvider("secret-b", b), client); err != nil {
		t.Fatal(err)
	}
	if value, err := client.h.Role(secret.Role); code(err) != errs.PermissionDenied || value != nil {
		t.Fatalf("raw secret role exposed: %T %v", value, err)
	}
	if values, err := client.h.Roles(secret.Role); code(err) != errs.PermissionDenied || values != nil {
		t.Fatalf("raw secret roles exposed: %v %v", values, err)
	}
	if _, err := client.h.Secrets().Get(ctx, "secret://test/other"); code(err) != errs.PermissionDenied || a.gets != 0 || b.gets != 0 {
		t.Fatalf("undeclared ref reached backend: %v %d %d", err, a.gets, b.gets)
	}
	// 原始声明切片的后续修改不能扩大已授予的白名单。
	client.m.SecretRefs[0] = "secret://test/other"
	if _, err := client.h.Secrets().Get(ctx, "secret://test/other"); code(err) != errs.PermissionDenied {
		t.Fatal("manifest mutation expanded secrets grant")
	}
	value, err := client.h.Secrets().Get(ctx, "secret://test/token")
	if err != nil || string(value) != "fixture-only-value" || a.gets != 0 || b.gets != 1 {
		t.Fatalf("wrong provider: %q %v %d %d", value, err, a.gets, b.gets)
	}
	if _, err := client.h.Resources().Get(ctx, host.ResourceRef{Kind: "node", ID: "node_test"}); code(err) != errs.Unavailable {
		t.Fatalf("missing reader: %v", err)
	}
}

func TestSecretsMissingBackendAndDeclaration(t *testing.T) {
	ctx, _, _, r := runtime(t, registry.Options{})
	client := secretClient()
	if err := r.Load(ctx, client); err != nil {
		t.Fatal(err)
	}
	if _, err := client.h.Secrets().Get(ctx, "secret://test/token"); code(err) != errs.Unavailable {
		t.Fatalf("missing backend: %v", err)
	}
	if _, err := client.h.Secrets().Get(ctx, "secret://test/other"); code(err) != errs.PermissionDenied {
		t.Fatalf("undeclared ref should fail before backend: %v", err)
	}
}

func TestSecretsRejectInvalidManifest(t *testing.T) {
	for _, ref := range []string{"secret://test/*", "secret://test/token?value=hello", "raw-value"} {
		t.Run(ref, func(t *testing.T) {
			ctx, _, _, r := runtime(t, registry.Options{})
			client := secretClient()
			client.m.SecretRefs = []string{ref}
			if err := r.Load(ctx, client); code(err) != errs.InvalidInput || client.h != nil {
				t.Fatalf("invalid manifest loaded: %v", err)
			}
		})
	}
	ctx, _, _, r := runtime(t, registry.Options{})
	client := secretClient()
	client.m.Optional = nil
	if err := r.Load(ctx, client); code(err) != errs.InvalidInput {
		t.Fatalf("missing role declaration: %v", err)
	}
}
