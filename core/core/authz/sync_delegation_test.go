package authz

import (
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
)

func TestSyncDelegationScopeExpiryAndNoInternalBypass(t *testing.T) {
	f := newDelegationFixture(t)
	_, err := f.policy.SyncSet(f.owner, SyncDelegationSetInput{DelegateNode: "node_peer", Operations: []string{"sync.summary", "sync.pull"}, Resources: []string{"ws_a"}, ExpiresAt: time.Now().Add(time.Hour).UnixMilli()})
	if err != nil {
		t.Fatal(err)
	}
	remote := delegatedContext("node_peer", "prn_owner")
	if err := f.policy.Check(remote, Request{Node: "node_self", Operation: "sync.pull", Resources: []string{"ws_a"}}); err != nil {
		t.Fatalf("authorized sync request denied: %v", err)
	}
	if err := f.policy.Check(remote, Request{Node: "node_self", Operation: "sync.resync", Resources: []string{"ws_a"}}); err == nil || errs.Normalize(err).Code != errs.PermissionDenied {
		t.Fatalf("unlisted sync operation accepted: %v", err)
	}
	if err := f.policy.Check(remote, Request{Node: "node_self", Operation: "internal.read", Resources: []string{"ws_a"}}); err == nil || errs.Normalize(err).Code != errs.PermissionDenied {
		t.Fatalf("ordinary internal operation bypassed sync delegation: %v", err)
	}
	if err := f.policy.Check(remote, Request{Node: "node_self", Operation: "sync.pull", Resources: []string{"ws_a", "ws_b"}}); err == nil || errs.Normalize(err).Code != errs.PermissionDenied {
		t.Fatalf("partial resource scope accepted: %v", err)
	}
	if _, err := f.state.DB().Exec(`UPDATE authz_sync_delegation SET expires_at=? WHERE delegate_node=?`, time.Now().Add(-time.Minute).UnixMilli(), "node_peer"); err != nil {
		t.Fatal(err)
	}
	if err := f.policy.Check(remote, Request{Node: "node_self", Operation: "sync.pull", Resources: []string{"ws_a"}}); err == nil || errs.Normalize(err).Reason != "sync_delegation_expired" {
		t.Fatalf("expired sync grant accepted: %v", err)
	}
}

func TestSyncDelegationRejectsNonAuthorityResources(t *testing.T) {
	f := newDelegationFixture(t)
	if _, err := f.policy.SyncSet(f.owner, SyncDelegationSetInput{DelegateNode: "node_peer", Operations: []string{"sync.pull"}, Resources: []string{"ws_remote"}, ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}); err == nil || errs.Normalize(err).Reason != "sync_resource_authority_required" {
		t.Fatalf("remote workspace grant accepted: %v", err)
	}
	if _, err := f.policy.SyncSet(f.owner, SyncDelegationSetInput{DelegateNode: "node_peer", Operations: []string{"sync.pull"}, Resources: []string{"node_peer"}, ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}); err == nil || errs.Normalize(err).Reason != "sync_resource_authority_required" {
		t.Fatalf("foreign node grant accepted: %v", err)
	}
}

func TestSyncDelegationRequiresExplicitOperations(t *testing.T) {
	f := newDelegationFixture(t)
	if _, err := f.policy.SyncSet(f.owner, SyncDelegationSetInput{DelegateNode: "node_peer", Resources: []string{"ws_a"}, ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}); err == nil || errs.Normalize(err).Reason != "sync_delegation_scope_required" {
		t.Fatalf("sync delegation without operations accepted: %v", err)
	}
}
