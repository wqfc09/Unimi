package sync

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/store"
)

func TestPeerManifestOwnerCRUD(t *testing.T) {
	ctx := context.Background()
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"), "node_local")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.DB().ExecContext(ctx, `INSERT INTO authz_principal(id,label,is_owner,created_at) VALUES('prn_owner','owner',1,1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().ExecContext(ctx, `INSERT INTO res_node(id,label,path_name,pubkey,profile,platform,is_self,state,trusted_at) VALUES('node_peer','peer','peer','ed25519:test','minimal','linux',0,'trusted',1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().ExecContext(ctx, `INSERT INTO sync_peer(peer,mode,stale) VALUES('node_peer','idle',0)`); err != nil {
		t.Fatal(err)
	}
	m, err := NewPeerManifest(s, "node_local")
	if err != nil {
		t.Fatal(err)
	}
	owner := authz.WithPrincipal(ctx, authz.Principal{ID: "prn_owner", Access: authz.Access{Owner: true}})
	if err := m.SetMode(owner, PeerModeSetInput{Peer: "node_peer", Mode: "linked"}); err != nil {
		t.Fatal(err)
	}
	var mode string
	if err := s.DB().QueryRowContext(ctx, `SELECT mode FROM sync_peer WHERE peer='node_peer'`).Scan(&mode); err != nil || mode != "linked" {
		t.Fatalf("set peer mode: %s %v", mode, err)
	}
	item, err := m.Set(owner, PeerResourceSetInput{Peer: "node_peer", ResourceID: "ws_demo", Enabled: true})
	if err != nil || !item.Enabled {
		t.Fatalf("set manifest: %+v %v", item, err)
	}
	item, err = m.Set(owner, PeerResourceSetInput{Peer: "node_peer", ResourceID: "ws_demo", Enabled: false})
	if err != nil || item.Enabled {
		t.Fatalf("disable manifest: %+v %v", item, err)
	}
	items, err := m.List(owner, PeerResourceListInput{Peer: "node_peer"})
	if err != nil || len(items) != 1 || items[0].Enabled {
		t.Fatalf("list manifest: %+v %v", items, err)
	}
	if err := m.Delete(owner, PeerResourceDeleteInput{Peer: "node_peer", ResourceID: "ws_demo"}); err != nil {
		t.Fatal(err)
	}
	if items, err := m.List(owner, PeerResourceListInput{}); err != nil || len(items) != 0 {
		t.Fatalf("delete manifest: %+v %v", items, err)
	}
	if _, err := m.Set(ctx, PeerResourceSetInput{Peer: "node_peer", ResourceID: "ws_demo", Enabled: true}); err == nil {
		t.Fatal("unauthenticated manifest write accepted")
	}
}

func TestPeerManifestDefinitionsExposeCRUD(t *testing.T) {
	m, err := NewPeerManifest(nil, "")
	if err == nil || m != nil {
		t.Fatal("invalid manifest configuration accepted")
	}
	// Definitions are independent of database state and are checked by the
	// app dispatcher when it publishes the Core operation catalog.
	m = &PeerManifest{}
	defs := m.Definitions()
	seen := map[string]bool{}
	for _, def := range defs {
		seen[def.Name] = true
	}
	for _, name := range []string{"sync.peer.mode.set", "sync.peer_resource.list", "sync.peer_resource.set", "sync.peer_resource.delete"} {
		if !seen[name] {
			t.Fatalf("manifest operation %s not registered", name)
		}
	}
}
