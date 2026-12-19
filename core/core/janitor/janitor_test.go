package janitor

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/core/store"
)

func TestPreviewRetainsOutboxUntilRemoteCursor(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "state.db")
	s, err := store.Open(ctx, dbPath, "node_local")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	old := time.Now().UTC().Add(-8 * 24 * time.Hour).UnixMilli()
	if _, err := s.DB().ExecContext(ctx, `INSERT INTO res_node(id,label,path_name,pubkey,profile,platform,is_self,state,trusted_at) VALUES('node_local','local','local','ed25519:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=','minimal','linux',1,'trusted',?),('node_peer','peer','peer','ed25519:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=','minimal','linux',0,'trusted',?)`, old, old); err != nil {
		t.Fatal(err)
	}
	if err := s.Emit(ctx, event.Event{Type: event.NodeStateChanged, Resource: "node_local", Data: []byte(`{"state":"trusted"}`)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().ExecContext(ctx, `UPDATE outbox SET delivered_at=?,at=? WHERE resource='node_local' AND seq=1`, old, old); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().ExecContext(ctx, `INSERT INTO consumer_cursor(consumer,source_node,resource_id,received_seq,applied_seq,updated_at) VALUES('plugin:test','node_local','node_local',1,1,?)`, old); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().ExecContext(ctx, `INSERT INTO sync_peer(peer,mode,stale) VALUES('node_peer','idle',0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().ExecContext(ctx, `INSERT INTO sync_peer_resource(peer,resource_id,enabled) VALUES('node_peer','node_local',1)`); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkRemoteSent(ctx, "node_peer", "node_local", "node_local", 1); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Add(time.Second)
	j, err := New(Config{DB: s.DB(), Home: filepath.Dir(dbPath), Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	preview, err := j.Preview(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range preview.Items {
		if item.Kind == KindOutbox {
			t.Fatal("outbox was eligible before remote ACK")
		}
	}
	if _, err := s.DB().ExecContext(ctx, `INSERT INTO sync_remote_cursor(peer,source_node,resource_id,applied_seq,updated_at) VALUES('node_peer','node_local','node_local',1,?)`, now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	preview, err = j.Preview(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, item := range preview.Items {
		if item.Kind == KindOutbox {
			found = true
		}
	}
	if !found {
		t.Fatal("outbox did not become eligible after remote ACK")
	}
}
