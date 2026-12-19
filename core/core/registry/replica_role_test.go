package registry

import (
	"context"
	"testing"

	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/roles/replica"
)

type replicaRoleFixture struct{}

func (replicaRoleFixture) Baseline(context.Context, replica.BaselineInput) (replica.BaselineReceipt, error) {
	return replica.BaselineReceipt{}, nil
}
func (replicaRoleFixture) Materialize(context.Context, replica.MaterializeInput) (replica.ReplicaReceipt, error) {
	return replica.ReplicaReceipt{}, nil
}
func (replicaRoleFixture) CaptureDelta(context.Context, replica.CaptureDeltaInput) (replica.DeltaReceipt, error) {
	return replica.DeltaReceipt{}, nil
}
func (replicaRoleFixture) Release(context.Context, replica.ReleaseInput) (replica.ReleaseReceipt, error) {
	return replica.ReleaseReceipt{}, nil
}
func (replicaRoleFixture) Capabilities() []host.Capability { return nil }

func TestReplicaMaterializerRoleIsRecognized(t *testing.T) {
	if !knownRole(replica.Role) || !implementsRole(replica.Role, replicaRoleFixture{}) {
		t.Fatal("replica.materializer role was not wired into the registry")
	}
}
