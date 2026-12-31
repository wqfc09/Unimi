package store

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/core/authz/nodekey"
)

func openTest(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(context.Background(), path, "node_test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return s
}

func testEvent() event.Event {
	return event.Event{Type: event.WorkspaceUpdated, Resource: "ws_test", ResourceVersion: "18446744073709551616", Data: []byte(`{"changed":true}`)}
}

func TestSchemaAndAtomicRollback(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "unimi.db")
	s := openTest(t, dbPath)
	rows, err := s.DB().QueryContext(ctx, `SELECT name,sql FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' AND name<>'goose_db_version'`)
	if err != nil {
		t.Fatal(err)
	}
	tables := map[string]bool{}
	for rows.Next() {
		var name, ddl string
		if err := rows.Scan(&name, &ddl); err != nil {
			t.Fatal(err)
		}
		tables[name] = true
		if !strings.HasSuffix(strings.TrimSpace(ddl), "STRICT") {
			t.Errorf("%s is not STRICT", name)
		}
		if strings.HasPrefix(name, "p_") {
			t.Errorf("plugin table in Core migration: %s", name)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	if len(tables) != 43 || !tables["work_stream"] || !tables["work_plan"] || !tables["sync_peer"] || !tables["sync_peer_resource"] || !tables["sync_remote_cursor"] || !tables["sync_remote_sent"] || !tables["sync_resource_version"] || !tables["authz_sync_delegation"] || !tables["agent_notification_cursor"] || !tables["authz_review"] || !tables["authz_node_delegation"] || !tables["authz_workspace_delegation"] || !tables["pairing_invitation"] || !tables["res_replica_baseline"] || !tables["res_replica"] || !tables["res_replica_lease"] || !tables["res_replica_artifact"] {
		t.Fatalf("Core tables: %v", tables)
	}
	var mode string
	var fk, busy int
	if err := s.DB().QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if err := s.DB().QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fk); err != nil {
		t.Fatal(err)
	}
	if err := s.DB().QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&busy); err != nil {
		t.Fatal(err)
	}
	if mode != "wal" || fk != 1 || busy != 5000 {
		t.Fatalf("mode=%s fk=%d busy=%d", mode, fk, busy)
	}
	sentinel := errors.New("abort business change")
	err = s.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO authz_principal(id,label,is_owner,created_at) VALUES ('prn_test','test',1,1)`); err != nil {
			return err
		}
		if err := s.Emit(ctx, testEvent()); err != nil {
			return err
		}
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("rollback error: %v", err)
	}
	for _, table := range []string{"authz_principal", "resource_seq", "outbox"} {
		var count int
		if err := s.DB().QueryRowContext(ctx, `SELECT count(*) FROM `+table).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("rollback left %s rows=%d", table, count)
		}
	}
	if err := s.Emit(ctx, testEvent()); err != nil {
		t.Fatal(err)
	}
	if err := s.Emit(ctx, testEvent()); err != nil {
		t.Fatal(err)
	}
	pending, err := s.Pending(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 2 || pending[0].Seq != 1 || pending[1].Seq != 2 || pending[0].ResourceVersion != "18446744073709551616" || pending[0].Signature == nil || pending[1].Signature == nil || pending[0].Signature.Domain != event.SignatureDomain || pending[0].Signature.Algorithm != event.SignatureAlgorithm {
		t.Fatalf("resource sequence: %+v", pending)
	}
	precise := testEvent()
	precise.At = time.Unix(1_735_000_000, 987_654_321).UTC()
	if err := s.Emit(ctx, precise); err != nil {
		t.Fatal(err)
	}
	pending, err = s.Pending(ctx, 10)
	if err != nil || len(pending) != 3 {
		t.Fatalf("precise event pending: len=%d err=%v", len(pending), err)
	}
	key, err := nodekey.LoadOrCreate(filepath.Join(filepath.Dir(dbPath), "node-key.pem"), false)
	if err != nil {
		t.Fatal(err)
	}
	raw, ok := strings.CutPrefix(key.Public(), "ed25519:")
	if !ok {
		t.Fatalf("unexpected public key format: %q", key.Public())
	}
	public, err := base64.StdEncoding.Strict().DecodeString(raw)
	if err != nil || len(public) != ed25519.PublicKeySize {
		t.Fatalf("decode public key: %v", err)
	}
	if err := pending[2].Verify(ed25519.PublicKey(public)); err != nil {
		t.Fatalf("pending event signature did not survive millisecond round-trip: %v", err)
	}
}

func TestRemoteCursorRequiresSentEvidence(t *testing.T) {
	ctx := context.Background()
	s := openTest(t, filepath.Join(t.TempDir(), "state.db"))
	if _, err := s.DB().ExecContext(ctx, `INSERT INTO res_node(id,label,path_name,pubkey,profile,platform,is_self,state,trusted_at) VALUES('node_peer','peer','peer','ed25519:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=','minimal','linux',0,'trusted',?)`, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().ExecContext(ctx, `INSERT INTO res_node(id,label,path_name,pubkey,profile,platform,is_self,state,trusted_at) VALUES('node_test','self','self','ed25519:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=','minimal','linux',1,'trusted',?)`, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := s.Emit(ctx, event.Event{Type: event.NodeStateChanged, Resource: "node_local", Data: []byte(`{"state":"trusted"}`)}); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordRemoteApplied(ctx, "node_peer", "node_test", "node_local", 1); err == nil {
		t.Fatal("unsent ACK was accepted")
	}
	if err := s.MarkRemoteSent(ctx, "node_peer", "node_test", "node_local", 1); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordRemoteApplied(ctx, "node_peer", "node_test", "node_local", 1); err != nil {
		t.Fatal(err)
	}
	if got, err := s.RemoteApplied(ctx, "node_peer", "node_test", "node_local"); err != nil || got != 1 {
		t.Fatalf("remote cursor = %d, %v", got, err)
	}
}

func TestPendingRemoteSendClaimRetriesAfterUnknownWrite(t *testing.T) {
	ctx := context.Background()
	s := openTest(t, filepath.Join(t.TempDir(), "state.db"))
	if _, err := s.DB().ExecContext(ctx, `INSERT INTO res_node(id,label,path_name,pubkey,profile,platform,is_self,state,trusted_at) VALUES('node_peer','peer','peer','ed25519:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=','minimal','linux',0,'trusted',?)`, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().ExecContext(ctx, `INSERT INTO res_node(id,label,path_name,pubkey,profile,platform,is_self,state,trusted_at) VALUES('node_test','self','self','ed25519:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=','minimal','linux',1,'trusted',?)`, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := s.Emit(ctx, testEvent()); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkRemoteSent(ctx, "node_peer", "node_test", "ws_test", 1); err != nil {
		t.Fatal(err)
	}
	if pending, err := s.PendingForPeer(ctx, "node_peer", 10); err != nil {
		t.Fatal(err)
	} else if len(pending) != 0 {
		t.Fatalf("fresh pending claim was retried immediately: %d", len(pending))
	}
	old := time.Now().UTC().Add(-6 * time.Minute).UnixMilli()
	if _, err := s.DB().ExecContext(ctx, `UPDATE sync_remote_sent SET attempted_at=? WHERE peer=? AND source_node=? AND resource_id=? AND seq=?`, old, "node_peer", "node_test", "ws_test", 1); err != nil {
		t.Fatal(err)
	}
	if pending, err := s.PendingForPeer(ctx, "node_peer", 10); err != nil {
		t.Fatal(err)
	} else if len(pending) != 1 {
		t.Fatalf("stale pending claim was not retried: %d", len(pending))
	}
	if err := s.ConfirmRemoteSent(ctx, "node_peer", "node_test", "ws_test", 1); err != nil {
		t.Fatal(err)
	}
	if pending, err := s.PendingForPeer(ctx, "node_peer", 10); err != nil {
		t.Fatal(err)
	} else if len(pending) != 0 {
		t.Fatalf("confirmed send remained pending: %d", len(pending))
	}
}

func TestRestartDeliveryAndConsumerDeduplication(t *testing.T) {
	ctx := context.Background()
	// 子进程提交后通知父进程，等待被强制终止；不执行数据库 Close。
	if path := os.Getenv("UNIMI_STORE_CRASH_TEST_DB"); path != "" {
		s, err := Open(ctx, path, "node_test")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB().ExecContext(ctx, `CREATE TABLE test_consumer_receipt(id TEXT PRIMARY KEY) STRICT; CREATE TABLE test_consumer_effect(id TEXT PRIMARY KEY) STRICT`); err != nil {
			t.Fatal(err)
		}
		if err := s.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `INSERT INTO authz_principal VALUES ('prn_test','test',1,1)`); err != nil {
				return err
			}
			return s.Emit(ctx, testEvent())
		}); err != nil {
			t.Fatal(err)
		}
		fmt.Println("committed")
		time.Sleep(time.Hour)
		return
	}
	path := filepath.Join(t.TempDir(), "unimi.db")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestRestartDeliveryAndConsumerDeduplication$")
	cmd.Env = append(os.Environ(), "UNIMI_STORE_CRASH_TEST_DB="+path)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	scanner := bufio.NewScanner(stdout)
	if !scanner.Scan() || scanner.Text() != "committed" {
		t.Fatalf("child failed before commit: %q %v", scanner.Text(), scanner.Err())
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("child exited without being killed")
	}
	s := openTest(t, path)
	var principals int
	if err := s.DB().QueryRowContext(ctx, `SELECT count(*) FROM authz_principal`).Scan(&principals); err != nil || principals != 1 {
		t.Fatalf("business transaction lost: count=%d err=%v", principals, err)
	}
	consume := func(ctx context.Context, e event.Event) error {
		if e.Node != "node_test" || e.Seq != 1 {
			t.Fatalf("lost durable fields: %+v", e)
		}
		return s.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
			r, err := tx.ExecContext(ctx, `INSERT INTO test_consumer_receipt(id) VALUES (?) ON CONFLICT DO NOTHING`, e.ID)
			if err != nil {
				return err
			}
			n, err := r.RowsAffected()
			if err != nil || n == 0 {
				return err
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO test_consumer_effect(id) VALUES (?)`, e.ID)
			return err
		})
	}
	// 模拟消费者已提交，但投递确认在网络/进程故障中丢失。
	lostAck := errors.New("ack lost")
	if n, err := s.DeliverPending(ctx, 10, func(ctx context.Context, e event.Event) error {
		if err := consume(ctx, e); err != nil {
			return err
		}
		return lostAck
	}); n != 0 || !errors.Is(err, lostAck) {
		t.Fatalf("lost ack: n=%d err=%v", n, err)
	}
	if n, err := s.DeliverPending(ctx, 10, consume); n != 1 || err != nil {
		t.Fatalf("redelivery: n=%d err=%v", n, err)
	}
	if n, err := s.DeliverPending(ctx, 10, consume); n != 0 || err != nil {
		t.Fatalf("after ack: n=%d err=%v", n, err)
	}
	var count int
	if err := s.DB().QueryRowContext(ctx, `SELECT count(*) FROM test_consumer_effect`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("duplicate effect: %d", count)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openTest(t, path)
	pending, err := s.Pending(ctx, 10)
	if err != nil || len(pending) != 0 {
		t.Fatalf("ack was not durable: %v %+v", err, pending)
	}
}

func TestConcurrentOptimisticConflict(t *testing.T) {
	ctx := context.Background()
	s := openTest(t, filepath.Join(t.TempDir(), "unimi.db"))
	if _, err := s.DB().ExecContext(ctx, `CREATE TABLE test_version(id TEXT PRIMARY KEY, value TEXT NOT NULL, version INTEGER NOT NULL) STRICT; INSERT INTO test_version VALUES ('row','initial',1)`); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	var wg sync.WaitGroup
	for _, value := range []string{"first", "second"} {
		wg.Add(1)
		go func(value string) {
			defer wg.Done()
			<-start
			results <- s.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
				return CheckVersion(tx.ExecContext(ctx, `UPDATE test_version SET value=?,version=version+1 WHERE id='row' AND version=1`, value))
			})
		}(value)
	}
	close(start)
	wg.Wait()
	close(results)
	ok, conflicts := 0, 0
	for err := range results {
		if err == nil {
			ok++
			continue
		}
		var standard *errs.Error
		if !errors.As(err, &standard) || standard.Code != errs.Conflict {
			t.Fatalf("unexpected concurrent error: %v", err)
		}
		conflicts++
	}
	if ok != 1 || conflicts != 1 {
		t.Fatalf("success=%d conflict=%d", ok, conflicts)
	}
}

func TestBackupIncludesWALAndKeepsThree(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := openTest(t, filepath.Join(dir, "unimi.db"))
	if _, err := s.DB().ExecContext(ctx, `PRAGMA wal_autocheckpoint=0; INSERT INTO authz_principal VALUES ('prn_test','committed in WAL',1,1)`); err != nil {
		t.Fatal(err)
	}
	backupDir := filepath.Join(dir, "backup")
	for range 4 {
		if err := backup(ctx, s.DB(), backupDir); err != nil {
			t.Fatal(err)
		}
	}
	files, err := filepath.Glob(filepath.Join(backupDir, "unimi-*.db"))
	if err != nil || len(files) != 3 {
		t.Fatalf("backups=%v err=%v", files, err)
	}
	db, err := sql.Open("sqlite", files[len(files)-1])
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var label string
	if err := db.QueryRowContext(ctx, `SELECT label FROM authz_principal WHERE id='prn_test'`).Scan(&label); err != nil {
		t.Fatal(err)
	}
	if label != "committed in WAL" {
		t.Fatalf("backup lost committed WAL row: %q", label)
	}
}
