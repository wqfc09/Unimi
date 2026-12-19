package resource

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/wqfc09/unimi/core/contract/event"
)

func TestUpdateNodeChangesMetadataAndEmitsEvent(t *testing.T) {
	f := setup(t)
	if _, err := f.state.DB().Exec(`INSERT INTO res_node(id,label,path_name,pubkey,profile,platform,is_self,state,trusted_at) VALUES('node_peer','peer','Peer','public-key-fixture','minimal','linux',0,'trusted',1)`); err != nil {
		t.Fatal(err)
	}
	before, err := f.state.Pending(f.ctx, 20)
	if err != nil {
		t.Fatal(err)
	}
	label, lifecycle, trust := "Updated peer", "resident", "family"
	updated, err := f.manager.UpdateNode(f.ctx, NodeUpdateInput{Node: "node_peer", Label: &label, Lifecycle: &lifecycle, Trust: &trust})
	if err != nil {
		t.Fatal(err)
	}
	if updated.Label != label || updated.Lifecycle != lifecycle || updated.Trust != trust || updated.PathName != "Peer" || updated.PublicKey != "public-key-fixture" || updated.IsSelf {
		t.Fatalf("updated node=%+v", updated)
	}
	var storedLabel, storedLifecycle, storedTrust, pathName, publicKey string
	if err := f.state.DB().QueryRow(`SELECT label,lifecycle,trust,path_name,pubkey FROM res_node WHERE id='node_peer'`).Scan(&storedLabel, &storedLifecycle, &storedTrust, &pathName, &publicKey); err != nil {
		t.Fatal(err)
	}
	if storedLabel != label || storedLifecycle != lifecycle || storedTrust != trust || pathName != "Peer" || publicKey != "public-key-fixture" {
		t.Fatalf("stored node=%s/%s/%s path=%s key=%s", storedLabel, storedLifecycle, storedTrust, pathName, publicKey)
	}
	after, err := f.state.Pending(f.ctx, 20)
	if err != nil || len(after) != len(before)+1 {
		t.Fatalf("events before=%d after=%d err=%v", len(before), len(after), err)
	}
	last := after[len(after)-1]
	if last.Type != event.NodeStateChanged || last.Resource != "node_peer" {
		t.Fatalf("event=%+v", last)
	}
	var data map[string]string
	if err := json.Unmarshal(last.Data, &data); err != nil || data["label"] != label || data["lifecycle"] != lifecycle || data["trust"] != trust {
		t.Fatalf("event data=%s err=%v", last.Data, err)
	}

	updated, err = f.manager.UpdateNode(f.ctx, NodeUpdateInput{Node: "node_peer", Label: &label, Lifecycle: &lifecycle, Trust: &trust})
	if err != nil || updated.Label != label {
		t.Fatalf("idempotent update=%+v err=%v", updated, err)
	}
	unchanged, err := f.state.Pending(f.ctx, 20)
	if err != nil || len(unchanged) != len(after) {
		t.Fatalf("idempotent event count=%d want=%d err=%v", len(unchanged), len(after), err)
	}
}

func TestUpdateNodeAllowsSelfMetadataOnly(t *testing.T) {
	f := setup(t)
	var beforePath, beforeKey string
	if err := f.state.DB().QueryRow(`SELECT path_name,pubkey FROM res_node WHERE is_self=1`).Scan(&beforePath, &beforeKey); err != nil {
		t.Fatal(err)
	}
	label, lifecycle, trust := "Local node", "ephemeral", "commercial"
	updated, err := f.manager.UpdateNode(f.ctx, NodeUpdateInput{Node: "node_test_mac", Label: &label, Lifecycle: &lifecycle, Trust: &trust})
	if err != nil {
		t.Fatal(err)
	}
	if !updated.IsSelf || updated.Label != label || updated.Lifecycle != lifecycle || updated.Trust != trust || updated.PathName != beforePath || updated.PublicKey != beforeKey {
		t.Fatalf("self update=%+v", updated)
	}
	var pathName, publicKey string
	if err := f.state.DB().QueryRow(`SELECT path_name,pubkey FROM res_node WHERE is_self=1`).Scan(&pathName, &publicKey); err != nil {
		t.Fatal(err)
	}
	if pathName != beforePath || publicKey != beforeKey {
		t.Fatalf("self identity changed path=%s key=%s", pathName, publicKey)
	}
}

func TestUpdateNodeRejectsEmptyAndInvalidPatch(t *testing.T) {
	f := setup(t)
	for name, input := range map[string]NodeUpdateInput{
		"empty":       {Node: "node_test_mac"},
		"blank label": {Node: "node_test_mac", Label: stringPtr("  ")},
		"lifecycle":   {Node: "node_test_mac", Lifecycle: stringPtr("unknown")},
		"trust":       {Node: "node_test_mac", Trust: stringPtr("unknown")},
	} {
		if _, err := f.manager.UpdateNode(context.Background(), input); reason(err) == "" {
			t.Fatalf("%s patch accepted", name)
		}
	}
	events, err := f.state.Pending(f.ctx, 20)
	if err != nil || len(events) != 1 || events[0].Type != event.NodeStateChanged {
		t.Fatalf("invalid updates emitted events=%+v err=%v", events, err)
	}
}

func stringPtr(value string) *string { return &value }
