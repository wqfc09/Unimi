package sandbox

import (
	"context"
	"errors"
	"testing"

	"github.com/wqfc09/unimi/core/contract/host"
	role "github.com/wqfc09/unimi/core/contract/roles/sandbox"
)

func TestConfiguredBackendRejectsMissingAssembly(t *testing.T) {
	if status, err := (&Backend{}).Probe(context.Background()); err != nil || status.Ready || status.Reason != "trusted_assembly_missing" {
		t.Fatalf("default backend assembly guard: %+v %v", status, err)
	}
	b := NewLinuxBackend(LinuxSupervisorConfig{})
	status, err := b.Probe(context.Background())
	if err == nil || status.Ready || status.Reason == "" {
		t.Fatalf("unconfigured Linux backend reported ready: %+v %v", status, err)
	}
	if h, err := b.Create(context.Background(), role.Spec{}); err == nil || h.ID != "" {
		t.Fatalf("missing assembly created sandbox: %+v %v", h, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := b.Probe(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled probe: %v", err)
	}
	m := NewLinuxModule(LinuxSupervisorConfig{})
	h := &sandboxRoleHost{}
	if err := m.Provision(context.Background(), h); err == nil || h.backend != nil {
		t.Fatalf("unavailable module registered a ready role: %v", err)
	}
	if err := m.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := m.Provision(context.Background(), h); err == nil {
		t.Fatal("closed module accepted provisioning")
	}
}

type sandboxRoleHost struct {
	host.Host
	backend role.Backend
}

func (h *sandboxRoleHost) ProvideRole(name string, impl any) error {
	if name != role.Role {
		panic("unexpected role")
	}
	h.backend = impl.(role.Backend)
	return nil
}
