package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
)

func TestApplyEventCursorsAtomic(t *testing.T) {
	ctx := context.Background()
	s := openTest(t, filepath.Join(t.TempDir(), "state.db"))
	if _, err := s.DB().ExecContext(ctx, `CREATE TABLE cursor_projection(id TEXT PRIMARY KEY) STRICT`); err != nil {
		t.Fatal(err)
	}
	wantErr := errors.New("projection rejected")
	if err := s.ApplyEvent(ctx, "consumer:test", "node_source", "ws_fixture", 1, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO cursor_projection(id) VALUES('ev_one')`); err != nil {
			return err
		}
		return wantErr
	}); !errors.Is(err, wantErr) {
		t.Fatalf("ApplyEvent error = %v, want %v", err, wantErr)
	}
	if _, err := s.Cursor(ctx, "consumer:test", "node_source", "ws_fixture"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("failed ApplyEvent cursor = %v, want no row", err)
	}
	var count int
	if err := s.DB().QueryRowContext(ctx, `SELECT count(*) FROM cursor_projection`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("failed ApplyEvent projection count=%d err=%v", count, err)
	}
	if err := s.ApplyEvent(ctx, "consumer:test", "node_source", "ws_fixture", 1, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO cursor_projection(id) VALUES('ev_one')`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	cursor, err := s.Cursor(ctx, "consumer:test", "node_source", "ws_fixture")
	if err != nil {
		t.Fatal(err)
	}
	if cursor.ReceivedSeq != 1 || cursor.AppliedSeq != 1 {
		t.Fatalf("cursor = %+v", cursor)
	}
	if err := s.MarkReceived(ctx, "consumer:test", "node_source", "ws_fixture", 2); err != nil {
		t.Fatal(err)
	}
	cursor, err = s.Cursor(ctx, "consumer:test", "node_source", "ws_fixture")
	if err != nil {
		t.Fatal(err)
	}
	if cursor.ReceivedSeq != 2 || cursor.AppliedSeq != 1 {
		t.Fatalf("received/applied transition = %+v", cursor)
	}
}
