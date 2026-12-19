package files

import (
	"context"
	"sync"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/roles/replica"
)

// replicaSlot lets the standalone files module publish the role before the
// server has selected its snapshot provider. The trusted assembly binds the
// concrete CheckoutManager before exposing operations.
type replicaSlot struct {
	mu       sync.RWMutex
	provider replica.Provider
}

func (s *replicaSlot) bind(provider replica.Provider) error {
	if provider == nil {
		return errs.New(errs.InvalidInput, "replica_provider_required", "Replica provider 不能为空")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.provider != nil {
		return errs.New(errs.Conflict, "replica_provider_exists", "Replica provider 已绑定")
	}
	s.provider = provider
	return nil
}

func (s *replicaSlot) get() (replica.Provider, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.provider == nil {
		return nil, errs.New(errs.Unavailable, "replica_provider_unavailable", "Replica provider 尚未完成可信装配")
	}
	return s.provider, nil
}

func (s *replicaSlot) Baseline(ctx context.Context, in replica.BaselineInput) (replica.BaselineReceipt, error) {
	p, err := s.get()
	if err != nil {
		return replica.BaselineReceipt{}, err
	}
	return p.Baseline(ctx, in)
}
func (s *replicaSlot) Materialize(ctx context.Context, in replica.MaterializeInput) (replica.ReplicaReceipt, error) {
	p, err := s.get()
	if err != nil {
		return replica.ReplicaReceipt{}, err
	}
	return p.Materialize(ctx, in)
}
func (s *replicaSlot) CaptureDelta(ctx context.Context, in replica.CaptureDeltaInput) (replica.DeltaReceipt, error) {
	p, err := s.get()
	if err != nil {
		return replica.DeltaReceipt{}, err
	}
	return p.CaptureDelta(ctx, in)
}
func (s *replicaSlot) Release(ctx context.Context, in replica.ReleaseInput) (replica.ReleaseReceipt, error) {
	p, err := s.get()
	if err != nil {
		return replica.ReleaseReceipt{}, err
	}
	return p.Release(ctx, in)
}
func (s *replicaSlot) Probe(ctx context.Context, in replica.ProbeInput) (replica.ProbeReceipt, error) {
	p, err := s.get()
	if err != nil {
		return replica.ProbeReceipt{Provider: "restic+manifest_copy", Mode: "manifest_copy", Reason: err.Error()}, nil
	}
	return p.Probe(ctx, in)
}
func (s *replicaSlot) Inspect(ctx context.Context, in replica.InspectInput) (replica.InspectReceipt, error) {
	p, err := s.get()
	if err != nil {
		return replica.InspectReceipt{}, err
	}
	return p.Inspect(ctx, in)
}
func (s *replicaSlot) Capabilities() []host.Capability {
	p, err := s.get()
	if err != nil {
		return []host.Capability{{Name: replica.Role + "@" + replica.Version, Ready: false, Reason: "Replica provider 尚未完成可信装配"}}
	}
	return p.Capabilities()
}

var _ replica.Provider = (*replicaSlot)(nil)
