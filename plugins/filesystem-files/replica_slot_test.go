package files

import (
	"testing"

	"github.com/wqfc09/unimi/core/contract/roles/replica"
)

func TestFilesManifestPublishesReplicaSlot(t *testing.T) {
	provision, ok := (&Module{}).Manifest().Provides[replica.Role]
	if !ok || provision.Version != replica.Version || !provision.Multi {
		t.Fatalf("files manifest did not publish a multi replica slot: %#v", provision)
	}
}
