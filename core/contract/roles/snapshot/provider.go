package snapshot

import (
	"context"

	"github.com/wqfc09/unimi/core/contract/roles/replica"
	"github.com/wqfc09/unimi/core/contract/roles/transport"
)

// PresenceProvider is an optional Storage Provider capability. It observes
// provider-owned Snapshot indexes and returns Core-neutral Presence facts.
// Core never interprets provider-native paths or credentials.
//
// It is intentionally separate from Store: local providers that do not expose
// a remote index keep the frozen Store contract unchanged.
type PresenceProvider interface {
	ObservePresence(context.Context, PresenceRequest) ([]PresenceObservation, error)
}

// PresenceRequest identifies the Snapshot whose provider-owned locations should
// be observed. The provider fills ObservedAt/FreshUntil and verifies the
// returned Presence before handing it to Core.
type PresenceRequest struct {
	Workspace string `json:"workspace"`
	Snapshot  string `json:"snapshot"`
	Revision  string `json:"revision,omitempty"`
}

// ReplicaProvider is an optional Storage Provider capability. It reuses the
// existing replica.materializer contract instead of duplicating Replica input
// and receipt types in snapshot.store.
type ReplicaProvider interface {
	replica.Materializer
}

// TransferProvider is an optional Storage Provider capability. It reuses the
// existing transport snapshot fetch contract; provider-specific credentials and
// paths remain on the participating Nodes.
type TransferProvider interface {
	transport.SnapshotFetcher
}
