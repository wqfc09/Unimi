package feed

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/core/store"
)

func TestFeedResumesFromCursorAndExpiresPrunedCursor(t *testing.T) {
	ctx := context.Background()
	state, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"), "node_local")
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	feed := New(state.DB())
	head, err := feed.Head(ctx)
	if err != nil || head != "0" {
		t.Fatalf("empty head = %q, %v", head, err)
	}
	for _, resource := range []string{"work_a", "work_b", "work_c"} {
		if err := state.Emit(ctx, event.Event{Type: event.WorkStateChanged, Resource: resource, Data: json.RawMessage(`{"secret":"x"}`)}); err != nil {
			t.Fatal(err)
		}
	}
	events, err := feed.After(ctx, head, 10)
	if err != nil || len(events) != 3 || events[0].Resource != "work_a" || events[2].Cursor == "" {
		t.Fatalf("events = %+v, %v", events, err)
	}
	rest, err := feed.After(ctx, events[0].Cursor, 10)
	if err != nil || len(rest) != 2 || rest[0].Resource != "work_b" {
		t.Fatalf("resume = %+v, %v", rest, err)
	}
	if _, err := feed.After(ctx, "99", 10); !errors.Is(err, ErrCursorExpired) {
		t.Fatalf("future cursor err = %v", err)
	}
	if _, err := state.DB().ExecContext(ctx, `DELETE FROM outbox WHERE resource IN ('work_a','work_b')`); err != nil {
		t.Fatal(err)
	}
	if _, err := feed.After(ctx, "0", 10); !errors.Is(err, ErrCursorExpired) {
		t.Fatalf("pruned cursor err = %v", err)
	}
	if got, err := feed.After(ctx, events[1].Cursor, 10); err != nil || len(got) != 1 {
		t.Fatalf("cursor just before oldest = %+v, %v", got, err)
	}
}
