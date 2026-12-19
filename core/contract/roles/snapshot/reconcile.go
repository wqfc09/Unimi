package snapshot

import (
	"encoding/hex"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/wqfc09/unimi/core/contract/ids"
)

// Presence is a node-authored observation that one provider has a Snapshot.
// Provider and ArtifactRef are opaque; Core never interprets them as paths.
type Presence struct {
	Workspace    string    `json:"workspace"`
	Snapshot     string    `json:"snapshot"`
	Revision     string    `json:"revision"`
	Node         string    `json:"node"`
	Provider     string    `json:"provider"`
	ArtifactRef  string    `json:"artifact_ref"`
	SizeBytes    int64     `json:"size_bytes"`
	DigestSHA256 string    `json:"digest_sha256"`
	CreatedAt    time.Time `json:"created_at"`
}

// PresenceObservation is a cached or freshly queried presence fact. A cache
// past FreshUntil may still be shown, but cannot authorize a fetch.
type PresenceObservation struct {
	Presence   Presence  `json:"presence"`
	ObservedAt time.Time `json:"observed_at"`
	FreshUntil time.Time `json:"fresh_until"`
	Verified   bool      `json:"verified"`
}

type ReconcileAction string

const (
	ReconcileNoop        ReconcileAction = "noop"
	ReconcileFetch       ReconcileAction = "fetch"
	ReconcileLocate      ReconcileAction = "locate"
	ReconcileStale       ReconcileAction = "stale"
	ReconcileUnavailable ReconcileAction = "unavailable"
)

type ReconcileRequest struct {
	Workspace    string
	Snapshot     string
	WantRevision string
	Now          time.Time
	Local        *Presence
	Remote       []PresenceObservation
}

type ReconcileResult struct {
	Action ReconcileAction
	Source *PresenceObservation
	Reason string
}

func (p Presence) Validate() error {
	if kind, _, err := ids.Parse(p.Workspace); err != nil || kind != ids.KindWorkspace {
		return errors.New("presence workspace has invalid ID format")
	}
	if kind, _, err := ids.Parse(p.Snapshot); err != nil || kind != ids.KindSnapshot {
		return errors.New("presence snapshot has invalid ID format")
	}
	if strings.TrimSpace(p.Revision) == "" || strings.TrimSpace(p.Node) == "" || strings.TrimSpace(p.Provider) == "" || strings.TrimSpace(p.ArtifactRef) == "" {
		return errors.New("presence requires revision, node, provider and artifact_ref")
	}
	if p.SizeBytes < 0 || p.CreatedAt.IsZero() {
		return errors.New("presence has invalid size or created_at")
	}
	if len(p.DigestSHA256) != 64 {
		return errors.New("presence digest must be a SHA-256 hex digest")
	}
	if _, err := hex.DecodeString(p.DigestSHA256); err != nil {
		return errors.New("presence digest must be a SHA-256 hex digest")
	}
	return nil
}

// Reconcile chooses a source from local facts and cached remote observations.
// It never copies bytes and never treats stale cache as authorization.
func Reconcile(in ReconcileRequest) (ReconcileResult, error) {
	if in.Now.IsZero() {
		return ReconcileResult{}, errors.New("reconcile now is required")
	}
	if kind, _, err := ids.Parse(in.Workspace); err != nil || kind != ids.KindWorkspace {
		return ReconcileResult{}, errors.New("reconcile workspace has invalid ID format")
	}
	if kind, _, err := ids.Parse(in.Snapshot); err != nil || kind != ids.KindSnapshot {
		return ReconcileResult{}, errors.New("reconcile snapshot has invalid ID format")
	}
	if in.Local != nil {
		if err := in.Local.Validate(); err != nil {
			return ReconcileResult{}, err
		}
		if in.Local.Workspace != in.Workspace || in.Local.Snapshot != in.Snapshot {
			return ReconcileResult{}, errors.New("local presence does not match request")
		}
	}
	candidates := make([]PresenceObservation, 0, len(in.Remote))
	for _, obs := range in.Remote {
		if err := obs.Presence.Validate(); err != nil {
			return ReconcileResult{}, err
		}
		if obs.Presence.Workspace != in.Workspace || obs.Presence.Snapshot != in.Snapshot {
			continue
		}
		if !obs.Verified {
			continue
		}
		candidates = append(candidates, obs)
	}
	sort.SliceStable(candidates, func(i, j int) bool { return candidates[i].Presence.CreatedAt.After(candidates[j].Presence.CreatedAt) })
	var selected *PresenceObservation
	for i := range candidates {
		if in.WantRevision == "" || candidates[i].Presence.Revision == in.WantRevision {
			selected = &candidates[i]
			break
		}
	}
	if selected == nil {
		if len(candidates) == 0 {
			return ReconcileResult{Action: ReconcileLocate, Reason: "presence_not_cached"}, nil
		}
		return ReconcileResult{Action: ReconcileStale, Source: &candidates[0], Reason: "requested_revision_not_present"}, nil
	}
	if in.Local != nil && in.Local.Revision == selected.Presence.Revision && in.Local.DigestSHA256 == selected.Presence.DigestSHA256 && in.Local.SizeBytes == selected.Presence.SizeBytes {
		return ReconcileResult{Action: ReconcileNoop, Source: selected, Reason: "local_matches_presence"}, nil
	}
	if !selected.FreshUntil.After(in.Now) {
		return ReconcileResult{Action: ReconcileStale, Source: selected, Reason: "presence_cache_expired"}, nil
	}
	return ReconcileResult{Action: ReconcileFetch, Source: selected, Reason: "local_missing_or_different"}, nil
}
