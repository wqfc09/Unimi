package app

import (
	"testing"

	"github.com/wqfc09/unimi/core/contract/roles/replica"
	agentenv "github.com/wqfc09/unimi/plugins/runtime-agent-env"
)

func TestAgentApplicationPublishesReplicaProviderRole(t *testing.T) {
	m := (&agentApplication{Module: &agentenv.Module{}}).Manifest()
	provision, ok := m.Provides[replica.Role]
	if !ok || provision.Version != replica.Version || !provision.Multi {
		t.Fatalf("agent manifest did not publish a multi replica provider: %#v", provision)
	}
}
