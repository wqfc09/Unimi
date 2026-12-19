package keynode

import (
	"context"
	"reflect"
	"testing"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/roles/secret"
)

type remotePrincipalKey struct{}

type remoteTestHost struct {
	host.Host
	provided  any
	principal func(context.Context) (string, error)
}

func (h *remoteTestHost) ProvideRole(role string, impl any) error {
	if role != secret.Role {
		return errs.New(errs.InvalidInput, "unexpected_role", "测试宿主收到意外角色")
	}
	h.provided = impl
	return nil
}

func (h *remoteTestHost) Principal(ctx context.Context) (string, error) {
	return h.principal(ctx)
}

func TestRemoteModuleUsesCurrentPrincipalAndRejectsWrites(t *testing.T) {
	type fetchCall struct{ principal, ref string }
	var calls []fetchCall
	module, err := NewRemote(func(_ context.Context, principal, ref string) ([]byte, error) {
		calls = append(calls, fetchCall{principal: principal, ref: ref})
		return []byte(principal), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	h := &remoteTestHost{principal: func(ctx context.Context) (string, error) {
		principal, _ := ctx.Value(remotePrincipalKey{}).(string)
		if principal == "" {
			return "", errs.New(errs.PermissionDenied, "principal_required", "需要已验证身份")
		}
		return principal, nil
	}}
	if err := module.Provision(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	backend, ok := h.provided.(secret.Backend)
	if !ok {
		t.Fatal("module did not provide secret.backend")
	}
	if _, err := backend.Get(context.Background(), "secret://test/item"); errs.Normalize(err).Reason != "remote_secret_principal_unavailable" || errs.Normalize(err).Code != errs.Unavailable {
		t.Fatalf("read without a principal was not rejected: %v", err)
	}
	users := []string{string(ids.NewPrincipal()), string(ids.NewPrincipal())}
	for _, principal := range users {
		ctx := context.WithValue(context.Background(), remotePrincipalKey{}, principal)
		value, err := backend.Get(ctx, "secret://test/item")
		if err != nil || string(value) != principal {
			t.Fatalf("read for %s: value=%q err=%v", principal, value, err)
		}
	}
	if want := []fetchCall{{principal: users[0], ref: "secret://test/item"}, {principal: users[1], ref: "secret://test/item"}}; !reflect.DeepEqual(calls, want) {
		t.Fatalf("fetch did not receive the current caller: %+v", calls)
	}
	if err := backend.Set(context.Background(), "secret://test/item", []byte("ignored")); errs.Normalize(err).Code != errs.PermissionDenied {
		t.Fatalf("remote backend accepted or failed to reject Set: %v", err)
	}
	if err := backend.Delete(context.Background(), "secret://test/item"); errs.Normalize(err).Code != errs.PermissionDenied {
		t.Fatalf("remote backend accepted or failed to reject Delete: %v", err)
	}
	if _, err := backend.List(context.Background(), "secret://test/"); errs.Normalize(err).Code != errs.PermissionDenied {
		t.Fatalf("remote backend accepted or failed to reject List: %v", err)
	}
	capabilities := module.Capabilities()
	if len(capabilities) != 2 || capabilities[0].Name != secret.Role || capabilities[1].Name != "secret.backend.read_only" || !capabilities[0].Ready || !capabilities[1].Ready {
		t.Fatalf("remote read-only capability is not exposed: %+v", capabilities)
	}
}
