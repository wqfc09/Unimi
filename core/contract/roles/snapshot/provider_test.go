package snapshot

import (
	"context"
	"testing"

	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/roles/replica"
	"github.com/wqfc09/unimi/core/contract/roles/transport"
)

type presenceCapabilityFixture struct{}

func (presenceCapabilityFixture) ObservePresence(context.Context, PresenceRequest) ([]PresenceObservation, error) {
	return nil, nil
}

type replicaCapabilityFixture struct{}

func (replicaCapabilityFixture) Baseline(context.Context, replica.BaselineInput) (replica.BaselineReceipt, error) {
	return replica.BaselineReceipt{}, nil
}
func (replicaCapabilityFixture) Materialize(context.Context, replica.MaterializeInput) (replica.ReplicaReceipt, error) {
	return replica.ReplicaReceipt{}, nil
}
func (replicaCapabilityFixture) CaptureDelta(context.Context, replica.CaptureDeltaInput) (replica.DeltaReceipt, error) {
	return replica.DeltaReceipt{}, nil
}
func (replicaCapabilityFixture) Release(context.Context, replica.ReleaseInput) (replica.ReleaseReceipt, error) {
	return replica.ReleaseReceipt{}, nil
}
func (replicaCapabilityFixture) Capabilities() []host.Capability { return nil }

type transferCapabilityFixture struct{}

func (transferCapabilityFixture) FetchSnapshot(context.Context, transport.SnapshotFetchRequest) (transport.SnapshotFetchReceipt, error) {
	return transport.SnapshotFetchReceipt{}, nil
}

func TestOptionalProviderCapabilitiesRemainSeparate(t *testing.T) {
	var _ PresenceProvider = presenceCapabilityFixture{}
	var _ ReplicaProvider = replicaCapabilityFixture{}
	var _ TransferProvider = transferCapabilityFixture{}
}
