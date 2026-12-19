package sync

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/core/store"
)

func TestApplySnapshotPresenceEventStoresNodeFact(t *testing.T) {
	s, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "state.db"), "node_local")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now().UTC().Truncate(time.Millisecond)
	data, _ := json.Marshal(map[string]any{"workspace": "ws_demo", "snapshot": "S-0001", "provider": "restic", "artifact_ref": "opaque-1", "revision": "rev-1", "digest_sha256": strings.Repeat("a", 64), "size_bytes": 12, "observed_at": now.Format(time.RFC3339Nano)})
	item := event.Event{Type: event.SnapshotPresent, Node: "node_peer", Resource: "S-0001", Data: data}
	if err := s.WithTx(context.Background(), func(ctx context.Context, tx *sql.Tx) error { return ApplySnapshotPresenceEvent(ctx, tx, item) }); err != nil {
		t.Fatal(err)
	}
	var source string
	if err := s.DB().QueryRow(`SELECT source_node FROM sync_snapshot_presence WHERE snapshot=?`, "S-0001").Scan(&source); err != nil || source != "node_peer" {
		t.Fatalf("source=%q err=%v", source, err)
	}
}
