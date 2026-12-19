package transport

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
)

type countingTransferTarget struct {
	imports int
}

func (f *countingTransferTarget) ImportTransfer(context.Context, SnapshotTransferOffer, io.Reader) (SnapshotFetchReceipt, error) {
	f.imports++
	return SnapshotFetchReceipt{}, nil
}

func TestSnapshotFetchRequestValidation(t *testing.T) {
	valid := SnapshotFetchRequest{Workspace: "ws_demo", Snapshot: "S-0001", Revision: "rev-1", SourceNode: "node_source", TargetNode: "node_target"}
	if err := valid.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, request := range map[string]SnapshotFetchRequest{
		"missing workspace":   {Snapshot: valid.Snapshot, Revision: valid.Revision, SourceNode: valid.SourceNode, TargetNode: valid.TargetNode},
		"same node":           {Workspace: valid.Workspace, Snapshot: valid.Snapshot, Revision: valid.Revision, SourceNode: valid.SourceNode, TargetNode: valid.SourceNode},
		"malformed workspace": {Workspace: "workspace", Snapshot: valid.Snapshot, Revision: valid.Revision, SourceNode: valid.SourceNode, TargetNode: valid.TargetNode},
		"malformed snapshot":  {Workspace: valid.Workspace, Snapshot: "S-1", Revision: valid.Revision, SourceNode: valid.SourceNode, TargetNode: valid.TargetNode},
		"malformed source":    {Workspace: valid.Workspace, Snapshot: valid.Snapshot, Revision: valid.Revision, SourceNode: "node source", TargetNode: valid.TargetNode},
		"surrounding space":   {Workspace: " ws_demo", Snapshot: valid.Snapshot, Revision: valid.Revision, SourceNode: valid.SourceNode, TargetNode: valid.TargetNode},
	} {
		t.Run(name, func(t *testing.T) {
			if err := request.Validate(); err == nil {
				t.Fatal("invalid request unexpectedly accepted")
			}
		})
	}
}

func TestSnapshotTransferCoordinatorIsSingleUseAndIntegrityBound(t *testing.T) {
	now := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
	req := SnapshotFetchRequest{Workspace: "ws_demo", Snapshot: "S-0001", Revision: "rev-1", SourceNode: "node_source", TargetNode: "node_target"}
	offer := SnapshotTransferOffer{TransferID: "tr_demo", Request: req, Provider: "restic", SizeBytes: 12, DigestSHA256: strings.Repeat("a", 64), ExpiresAt: now.Add(time.Minute)}
	c := NewSnapshotTransferCoordinator()
	if err := c.Create(offer, now); err != nil {
		t.Fatal(err)
	}
	if err := c.Create(offer, now); err != nil {
		t.Fatal(err)
	}
	if err := c.Start(offer.TransferID, now); err != nil {
		t.Fatal(err)
	}
	receipt := SnapshotFetchReceipt{TransferID: offer.TransferID, Workspace: req.Workspace, Snapshot: req.Snapshot, Revision: req.Revision, SourceNode: req.SourceNode, TargetNode: req.TargetNode, Provider: offer.Provider, ArtifactRef: "artifact_1", SizeBytes: offer.SizeBytes, DigestSHA256: offer.DigestSHA256, FetchedAt: now}
	if err := c.Complete(offer.TransferID, receipt); err != nil {
		t.Fatal(err)
	}
	if state, ok := c.State(offer.TransferID); !ok || state != TransferComplete {
		t.Fatalf("state=%q ok=%v", state, ok)
	}
	if err := c.Start(offer.TransferID, now); err == nil {
		t.Fatal("completed transfer unexpectedly restarted")
	}
}

func TestSnapshotTransferIssueOfferBindsProviderDescription(t *testing.T) {
	now := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
	req := SnapshotFetchRequest{Workspace: "ws_demo", Snapshot: "S-0001", Revision: "rev-1", SourceNode: "node_source", TargetNode: "node_target"}
	description := SnapshotTransferDescription{Provider: "restic", SizeBytes: 7, DigestSHA256: strings.Repeat("c", 64)}
	c := NewSnapshotTransferCoordinator()
	offer, err := c.IssueOffer("tr_issue", req, description, now.Add(time.Minute), now)
	if err != nil {
		t.Fatal(err)
	}
	if offer.Provider != description.Provider || offer.SizeBytes != description.SizeBytes || offer.DigestSHA256 != description.DigestSHA256 {
		t.Fatalf("offer did not preserve provider description: %+v", offer)
	}
}

func TestSnapshotTransferCoordinatorRejectsProviderMismatch(t *testing.T) {
	now := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
	req := SnapshotFetchRequest{Workspace: "ws_demo", Snapshot: "S-0001", Revision: "rev-1", SourceNode: "node_source", TargetNode: "node_target"}
	offer := SnapshotTransferOffer{TransferID: "tr_provider", Request: req, Provider: "restic", SizeBytes: 1, DigestSHA256: strings.Repeat("b", 64), ExpiresAt: now.Add(time.Minute)}
	c := NewSnapshotTransferCoordinator()
	if err := c.Create(offer, now); err != nil {
		t.Fatal(err)
	}
	if err := c.Start(offer.TransferID, now); err != nil {
		t.Fatal(err)
	}
	receipt := SnapshotFetchReceipt{TransferID: offer.TransferID, Workspace: req.Workspace, Snapshot: req.Snapshot, Revision: req.Revision, SourceNode: req.SourceNode, TargetNode: req.TargetNode, Provider: "other", ArtifactRef: "artifact_1", SizeBytes: offer.SizeBytes, DigestSHA256: offer.DigestSHA256, FetchedAt: now}
	if err := c.Complete(offer.TransferID, receipt); err == nil {
		t.Fatal("provider mismatch unexpectedly accepted")
	}
	if state, _ := c.State(offer.TransferID); state != TransferStarted {
		t.Fatalf("mismatched completion changed state to %q", state)
	}
}

func TestSnapshotTransferOfferRejectsExpiredOrWeakDigest(t *testing.T) {
	now := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
	req := SnapshotFetchRequest{Workspace: "ws_demo", Snapshot: "S-0001", Revision: "rev-1", SourceNode: "node_source", TargetNode: "node_target"}
	for name, offer := range map[string]SnapshotTransferOffer{
		"expired":     {TransferID: "tr_expired", Request: req, Provider: "restic", DigestSHA256: strings.Repeat("a", 64), ExpiresAt: now},
		"weak digest": {TransferID: "tr_weak", Request: req, Provider: "restic", DigestSHA256: "abc", ExpiresAt: now.Add(time.Minute)},
	} {
		t.Run(name, func(t *testing.T) {
			if err := offer.Validate(now); err == nil {
				t.Fatal("invalid offer unexpectedly accepted")
			}
		})
	}
}

func TestSnapshotTransferStatusRetainsRedactedFailureForReconcile(t *testing.T) {
	now := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
	req := SnapshotFetchRequest{Workspace: "ws_demo", Snapshot: "S-0001", Revision: "rev-1", SourceNode: "node_source", TargetNode: "node_target"}
	offer := SnapshotTransferOffer{TransferID: "tr_failure", Request: req, Provider: "restic", SizeBytes: 1, DigestSHA256: strings.Repeat("a", 64), ExpiresAt: now.Add(time.Minute)}
	c := NewSnapshotTransferCoordinator()
	if err := c.Create(offer, now); err != nil {
		t.Fatal(err)
	}
	if err := c.Start(offer.TransferID, now); err != nil {
		t.Fatal(err)
	}
	want := TransferFailure{Code: errs.UnknownOutcome, Reason: "peer_disconnected", SideEffect: errs.SideEffectPossible}
	if err := c.FailWith(offer.TransferID, want); err != nil {
		t.Fatal(err)
	}
	status, ok := c.Status(offer.TransferID)
	if !ok || status.State != TransferFailed || status.Failure == nil || *status.Failure != want {
		t.Fatalf("status=%+v ok=%v", status, ok)
	}
	status.Failure.Reason = "mutated"
	stored, _ := c.Status(offer.TransferID)
	if stored.Failure.Reason != want.Reason {
		t.Fatal("status returned a mutable failure pointer")
	}
}

func TestSnapshotTransferStartExpiredOfferBecomesFailed(t *testing.T) {
	now := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
	req := SnapshotFetchRequest{Workspace: "ws_demo", Snapshot: "S-0001", Revision: "rev-1", SourceNode: "node_source", TargetNode: "node_target"}
	offer := SnapshotTransferOffer{TransferID: "tr_expiring", Request: req, Provider: "restic", SizeBytes: 1, DigestSHA256: strings.Repeat("b", 64), ExpiresAt: now.Add(time.Minute)}
	c := NewSnapshotTransferCoordinator()
	if err := c.Create(offer, now); err != nil {
		t.Fatal(err)
	}
	if err := c.Start(offer.TransferID, now.Add(2*time.Minute)); err == nil {
		t.Fatal("expired transfer unexpectedly started")
	}
	status, ok := c.Status(offer.TransferID)
	if !ok || status.State != TransferFailed || status.Failure == nil || status.Failure.Reason != "transfer_offer_expired" {
		t.Fatalf("status=%+v ok=%v", status, ok)
	}
}

func TestSnapshotTransferReconnectReadsStatusWithoutRetryingImport(t *testing.T) {
	now := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
	req := SnapshotFetchRequest{Workspace: "ws_demo", Snapshot: "S-0001", Revision: "rev-1", SourceNode: "node_source", TargetNode: "node_target"}
	offer := SnapshotTransferOffer{TransferID: "tr_disconnect", Request: req, Provider: "fixture", SizeBytes: 1, DigestSHA256: strings.Repeat("c", 64), ExpiresAt: now.Add(time.Minute)}
	c := NewSnapshotTransferCoordinator()
	if err := c.Create(offer, now); err != nil {
		t.Fatal(err)
	}
	if err := c.Start(offer.TransferID, now); err != nil {
		t.Fatal(err)
	}
	target := &countingTransferTarget{}
	var provider SnapshotTransferTarget = target
	if _, err := provider.ImportTransfer(context.Background(), offer, strings.NewReader("x")); err != nil {
		t.Fatal(err)
	}
	if target.imports != 1 {
		t.Fatalf("imports=%d, want 1", target.imports)
	}
	if err := c.FailWith(offer.TransferID, TransferFailure{Code: errs.UnknownOutcome, Reason: "peer_disconnected", SideEffect: errs.SideEffectPossible}); err != nil {
		t.Fatal(err)
	}
	status, ok := c.Status(offer.TransferID)
	if !ok || status.State != TransferFailed || status.Failure == nil || status.Failure.Reason != "peer_disconnected" {
		t.Fatalf("status=%+v ok=%v", status, ok)
	}
	// Reconnect reconciliation is read-only. A caller may inspect Status, but
	// the coordinator must not invoke the provider or create a second import.
	if _, ok := c.Status(offer.TransferID); !ok {
		t.Fatal("transfer status disappeared during reconnect")
	}
	if target.imports != 1 {
		t.Fatalf("reconnect retried import: imports=%d", target.imports)
	}
	receipt := SnapshotFetchReceipt{TransferID: offer.TransferID, Workspace: req.Workspace, Snapshot: req.Snapshot, Revision: req.Revision, SourceNode: req.SourceNode, TargetNode: req.TargetNode, Provider: offer.Provider, ArtifactRef: "artifact_1", SizeBytes: offer.SizeBytes, DigestSHA256: offer.DigestSHA256, FetchedAt: now}
	if err := c.Complete(offer.TransferID, receipt); err == nil {
		t.Fatal("failed transfer unexpectedly accepted completion without explicit recovery")
	}
}

func TestSelectTransferModePrefersMatchingResticObjects(t *testing.T) {
	a := SnapshotTransferCapability{Provider: "restic", Modes: []TransferMode{TransferModeArchiveStream, TransferModeResticObjectCopy}, ChunkerParams: "chunker-a"}
	b := SnapshotTransferCapability{Provider: "restic", Modes: []TransferMode{TransferModeArchiveStream, TransferModeResticObjectCopy}, ChunkerParams: "chunker-a"}
	mode, err := SelectTransferMode(a, b)
	if err != nil || mode != TransferModeResticObjectCopy {
		t.Fatalf("mode=%q err=%v", mode, err)
	}
	b.ChunkerParams = "chunker-b"
	mode, err = SelectTransferMode(a, b)
	if err != nil || mode != TransferModeArchiveStream {
		t.Fatalf("fallback mode=%q err=%v", mode, err)
	}
}

func TestSnapshotFetchReceiptMustMatchRequest(t *testing.T) {
	request := SnapshotFetchRequest{Workspace: "ws_demo", Snapshot: "S-0001", Revision: "rev-1", SourceNode: "node_source", TargetNode: "node_target"}
	receipt := SnapshotFetchReceipt{Workspace: request.Workspace, Snapshot: request.Snapshot, Revision: request.Revision, SourceNode: request.SourceNode, TargetNode: request.TargetNode, Provider: "fixture", ArtifactRef: "artifact_1", FetchedAt: time.Now().UTC()}
	if err := receipt.ValidateFor(request); err != nil {
		t.Fatal(err)
	}
	receipt.Revision = "rev-stale"
	if err := receipt.ValidateFor(request); err == nil {
		t.Fatal("stale receipt unexpectedly accepted")
	}
}

func TestSnapshotFetchReceiptRejectsHostReferences(t *testing.T) {
	request := SnapshotFetchRequest{Workspace: "ws_demo", Snapshot: "S-0001", Revision: "rev-1", SourceNode: "node_source", TargetNode: "node_target"}
	for _, artifactRef := range []string{"/tmp/artifact", `..\\artifact`, "secret://restic/password", "secret_ref", "lease://ls_123", "lease_ref", `C:\\tmp\\artifact`} {
		t.Run(artifactRef, func(t *testing.T) {
			receipt := SnapshotFetchReceipt{Workspace: request.Workspace, Snapshot: request.Snapshot, Revision: request.Revision, SourceNode: request.SourceNode, TargetNode: request.TargetNode, Provider: "fixture", ArtifactRef: artifactRef, FetchedAt: time.Now().UTC()}
			if err := receipt.ValidateFor(request); err == nil {
				t.Fatalf("host reference unexpectedly accepted: %q", artifactRef)
			}
		})
	}
}
