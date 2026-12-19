package snapshot

import (
	"strings"
	"testing"
	"time"
)

func presence(rev, node string, at time.Time) Presence {
	return Presence{Workspace: "ws_demo", Snapshot: "S-0001", Revision: rev, Node: node, Provider: "restic", ArtifactRef: "artifact_" + node, SizeBytes: 3, DigestSHA256: strings.Repeat("a", 64), CreatedAt: at}
}

func TestReconcileFetchesFreshRemoteWhenLocalDiffers(t *testing.T) {
	now := time.Unix(100, 0)
	remote := presence("rev-2", "node_drive", now)
	got, err := Reconcile(ReconcileRequest{Workspace: "ws_demo", Snapshot: "S-0001", Now: now, Local: func() *Presence { p := presence("rev-1", "node_local", now.Add(-time.Minute)); return &p }(), Remote: []PresenceObservation{{Presence: remote, FreshUntil: now.Add(time.Hour), Verified: true}}})
	if err != nil || got.Action != ReconcileFetch || got.Source == nil {
		t.Fatalf("result=%+v err=%v", got, err)
	}
}

func TestReconcileNeverFetchesExpiredCache(t *testing.T) {
	now := time.Unix(100, 0)
	remote := presence("rev-1", "node_drive", now)
	got, err := Reconcile(ReconcileRequest{Workspace: "ws_demo", Snapshot: "S-0001", Now: now, Remote: []PresenceObservation{{Presence: remote, FreshUntil: now, Verified: true}}})
	if err != nil || got.Action != ReconcileStale {
		t.Fatalf("result=%+v err=%v", got, err)
	}
}

func TestReconcileLocatesWhenNoVerifiedPresence(t *testing.T) {
	now := time.Unix(100, 0)
	remote := presence("rev-1", "node_drive", now)
	got, err := Reconcile(ReconcileRequest{Workspace: "ws_demo", Snapshot: "S-0001", Now: now, Remote: []PresenceObservation{{Presence: remote, FreshUntil: now.Add(time.Hour), Verified: false}}})
	if err != nil || got.Action != ReconcileLocate {
		t.Fatalf("result=%+v err=%v", got, err)
	}
}

func TestReconcileNoopWhenLocalMatches(t *testing.T) {
	now := time.Unix(100, 0)
	p := presence("rev-1", "node_local", now)
	got, err := Reconcile(ReconcileRequest{Workspace: "ws_demo", Snapshot: "S-0001", Now: now, Local: &p, Remote: []PresenceObservation{{Presence: p, FreshUntil: now.Add(time.Hour), Verified: true}}})
	if err != nil || got.Action != ReconcileNoop {
		t.Fatalf("result=%+v err=%v", got, err)
	}
}

func TestPresenceRejectsInvalidDigest(t *testing.T) {
	p := presence("rev-1", "node_local", time.Unix(100, 0))
	p.DigestSHA256 = "not-a-digest"
	if err := p.Validate(); err == nil {
		t.Fatal("presence with invalid digest unexpectedly accepted")
	}
}
