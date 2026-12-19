package sync

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/core/store"
)

func TestMetadataProtectedFieldsNoOpAndVersionGuard(t *testing.T) {
	ctx := context.Background()
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"), "node_local")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	const remote = "node_remote"
	if _, err := s.DB().ExecContext(ctx, `INSERT INTO res_node(id,label,path_name,pubkey,profile,platform,is_self,state,trusted_at) VALUES(?,?,?,?,?,'linux',0,'trusted',?)`, remote, "remote", "remote", "ed25519:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=", "minimal", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	item := event.Event{Type: event.NodeStateChanged, Node: remote, Resource: remote, ResourceVersion: "10", At: time.Now().UTC(), Data: []byte(`{"state":"revoked","trust":"commercial"}`)}
	if err := s.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error { return ApplyMetadataEvent(ctx, tx, item) }); err != nil {
		t.Fatal(err)
	}
	var state, trust, version string
	if err := s.DB().QueryRowContext(ctx, `SELECT state,trust FROM res_node WHERE id=?`, remote).Scan(&state, &trust); err != nil {
		t.Fatal(err)
	}
	if state != "trusted" || trust != "own" {
		t.Fatalf("protected node fields changed: state=%s trust=%s", state, trust)
	}
	if err := s.DB().QueryRowContext(ctx, `SELECT resource_version FROM sync_resource_version WHERE source_node=? AND resource_id=?`, remote, remote).Scan(&version); err != nil || version != "10" {
		t.Fatalf("resource version = %q, %v", version, err)
	}
	item.Type = "snapshot.created"
	item.ResourceVersion = "9"
	if err := s.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error { return ApplyMetadataEvent(ctx, tx, item) }); err == nil {
		t.Fatal("older deferred event resource version was accepted")
	}
}

func TestNodeTrustPatchWithEnvelopeNodeIsConsumed(t *testing.T) {
	ctx := context.Background()
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"), "node_local")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	const remote = "node_remote"
	if _, err := s.DB().ExecContext(ctx, `INSERT INTO res_node(id,label,path_name,pubkey,profile,platform,is_self,state,trusted_at) VALUES('node_local','local','local','ed25519:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=','minimal','linux',1,'trusted',?)`, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().ExecContext(ctx, `INSERT INTO res_node(id,label,path_name,pubkey,profile,platform,is_self,state,trusted_at) VALUES(?,?,?,?,?,'linux',0,'trusted',?)`, remote, "remote", "remote", "ed25519:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=", "minimal", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	item := event.Event{Type: event.NodeStateChanged, Node: "node_local", Resource: remote, ResourceVersion: "11", At: time.Now().UTC(), Data: []byte(`{"node":"node_remote","state":"revoked"}`)}
	if err := s.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error { return ApplyMetadataEvent(ctx, tx, item) }); err != nil {
		t.Fatal(err)
	}
	var state, version string
	if err := s.DB().QueryRowContext(ctx, `SELECT state FROM res_node WHERE id=?`, remote).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "trusted" {
		t.Fatalf("receiver trust was changed by source patch: %s", state)
	}
	if err := s.DB().QueryRowContext(ctx, `SELECT resource_version FROM sync_resource_version WHERE source_node=? AND resource_id=?`, item.Node, item.Resource).Scan(&version); err != nil || version != "11" {
		t.Fatalf("resource version = %q, %v", version, err)
	}
}
