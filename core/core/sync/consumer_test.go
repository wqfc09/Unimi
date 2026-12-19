package sync

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/core/store"
)

func TestConsumerVerifiesContinuityAndAcksOnlyApplied(t *testing.T) {
	ctx := context.Background()
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"), "node_local")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	seed := make([]byte, ed25519.SeedSize)
	for i := range seed {
		seed[i] = byte(i + 1)
	}
	private := ed25519.NewKeyFromSeed(seed)
	public := private.Public().(ed25519.PublicKey)
	const source = "node_source"
	publicText := "ed25519:" + base64.StdEncoding.EncodeToString(public)
	if _, err := s.DB().ExecContext(ctx, `INSERT INTO res_node(id,label,path_name,pubkey,profile,platform,state,trusted_at) VALUES(?,?,?,?,?,'linux','trusted',?)`, source, "source", "source", publicText, "minimal", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().ExecContext(ctx, `CREATE TABLE projection(resource TEXT PRIMARY KEY, value TEXT NOT NULL) STRICT`); err != nil {
		t.Fatal(err)
	}
	c, err := NewConsumer(s, "node:local")
	if err != nil {
		t.Fatal(err)
	}
	makeEvent := func(seq int64, value string) event.Event {
		item, err := (event.Event{ID: eventID(seq), Type: event.WorkspaceUpdated, At: time.Unix(seq, 0).UTC(), Node: source, Resource: "ws_test", Seq: seq, Data: json.RawMessage(`{"value":"` + value + `"}`)}).Sign(private, source)
		if err != nil {
			t.Fatal(err)
		}
		return item
	}
	apply := func(ctx context.Context, tx *sql.Tx, item event.Event) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO projection(resource,value) VALUES(?,?) ON CONFLICT(resource) DO UPDATE SET value=excluded.value`, item.Resource, string(item.Data))
		return err
	}
	first, err := c.Receive(ctx, makeEvent(1, "one"), func(ctx context.Context, tx *sql.Tx, item event.Event) error {
		return apply(ctx, tx, item)
	})
	if err != nil || first.Disposition != Applied || first.Ack == nil || len(first.Ack.Events) != 1 || first.Ack.Events[0].AppliedSeq != 1 {
		t.Fatalf("first receive = %+v err=%v", first, err)
	}
	duplicate, err := c.Receive(ctx, makeEvent(1, "one"), func(context.Context, *sql.Tx, event.Event) error { return errors.New("must not apply") })
	if err != nil || duplicate.Disposition != Duplicate || duplicate.Ack == nil || len(duplicate.Ack.Events) != 1 || duplicate.Ack.Events[0].AppliedSeq != 1 {
		t.Fatalf("duplicate receive = %+v err=%v", duplicate, err)
	}
	failed, err := c.Receive(ctx, makeEvent(2, "two"), func(context.Context, *sql.Tx, event.Event) error {
		return errors.New("resource_projection_unavailable")
	})
	if err == nil || failed.Ack != nil {
		t.Fatalf("projection failure was acknowledged: %+v err=%v", failed, err)
	}
	var received, applied int64
	if err := s.DB().QueryRowContext(ctx, `SELECT received_seq,applied_seq FROM consumer_cursor WHERE consumer=? AND source_node=? AND resource_id=?`, "node:local", source, "ws_test").Scan(&received, &applied); err != nil {
		t.Fatal(err)
	}
	if received != 1 || applied != 1 {
		t.Fatalf("failed projection advanced cursor: received=%d applied=%d", received, applied)
	}
	var persisted int
	if err := s.DB().QueryRowContext(ctx, `SELECT count(*) FROM outbox WHERE node=? AND resource=? AND seq=?`, source, "ws_test", 2).Scan(&persisted); err != nil {
		t.Fatal(err)
	}
	if persisted != 0 {
		t.Fatalf("failed projection persisted an event: %d", persisted)
	}
	retry, err := c.Receive(ctx, makeEvent(2, "two"), apply)
	if err != nil || retry.Disposition != Applied || retry.Ack == nil || retry.Ack.Events[0].AppliedSeq != 2 {
		t.Fatalf("pending projection retry = %+v err=%v", retry, err)
	}
	gap, err := c.Receive(ctx, makeEvent(4, "four"), func(context.Context, *sql.Tx, event.Event) error { return nil })
	if err != nil || gap.Disposition != Gap || gap.ExpectedSeq != 3 || gap.Ack != nil {
		t.Fatalf("gap receive = %+v err=%v", gap, err)
	}
	var value string
	if err := s.DB().QueryRowContext(ctx, `SELECT value FROM projection WHERE resource='ws_test'`).Scan(&value); err != nil {
		t.Fatal(err)
	}
	if value != `{"value":"two"}` {
		t.Fatalf("projection value = %s", value)
	}
}

// eventID produces a stable event-shaped ID without depending on ULID timing.
func eventID(seq int64) ids.EventID {
	return ids.EventID("ev_01ARZ3NDEKTSV4RRFFQ69G5F" + string(rune('A'+seq)))
}
