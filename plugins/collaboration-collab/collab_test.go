package collab

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	_ "modernc.org/sqlite"
)

func TestOwnListAckAndRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "inbox.db")
	db := openTestDB(t, path)
	principal := string(ids.NewPrincipal())
	module := provision(t, db, principal)

	created, err := module.send(ctx, SendInput{Body: map[string]any{"reason": "authority offline", "count": json.Number("9007199254740993")}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	message := created.(SendOutput).Message
	if message.FromRef != principal || message.ToRef != principal || message.Kind != "decision_request" {
		t.Fatalf("created message identity or kind: %+v", message)
	}

	listed, err := module.list(ctx, ListInput{Limit: 50}, nil)
	if err != nil {
		t.Fatal(err)
	}
	items := listed.(ListOutput).Messages
	if len(items) != 1 || items[0].ID != message.ID || items[0].ProcessedAt != nil {
		t.Fatalf("pending list: %+v", items)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	// 重开相同数据库文件，确认 inbox 内容和迁移版本均已落盘。
	db = openTestDB(t, path)
	restarted := provision(t, db, principal)
	listed, err = restarted.list(ctx, ListInput{Limit: 50}, nil)
	if err != nil {
		t.Fatal(err)
	}
	items = listed.(ListOutput).Messages
	if len(items) != 1 || items[0].ID != message.ID {
		t.Fatalf("message did not survive restart: %+v", items)
	}
	if got, ok := items[0].Body["count"].(json.Number); !ok || got.String() != "9007199254740993" {
		t.Fatalf("large JSON number lost precision: %#v", items[0].Body["count"])
	}

	first, err := restarted.ack(ctx, AckInput{Message: message.ID}, nil)
	if err != nil {
		t.Fatal(err)
	}
	second, err := restarted.ack(ctx, AckInput{Message: message.ID}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if first.(AckOutput).ProcessedAt != second.(AckOutput).ProcessedAt {
		t.Fatalf("repeat ack changed processed_at: first=%+v second=%+v", first, second)
	}
	listed, err = restarted.list(ctx, ListInput{Limit: 50}, nil)
	if err != nil || len(listed.(ListOutput).Messages) != 0 {
		t.Fatalf("default list includes processed item: result=%+v err=%v", listed, err)
	}
	listed, err = restarted.list(ctx, ListInput{Limit: 50, IncludeProcessed: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	items = listed.(ListOutput).Messages
	if len(items) != 1 || items[0].ProcessedAt == nil || *items[0].ProcessedAt != first.(AckOutput).ProcessedAt {
		t.Fatalf("processed item projection: %+v", items)
	}
}

func TestPrincipalIsolationAndForgedSender(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t, filepath.Join(t.TempDir(), "inbox.db"))
	owner := string(ids.NewPrincipal())
	other := string(ids.NewPrincipal())
	module := provision(t, db, owner)

	var input SendInput
	if err := json.Unmarshal([]byte(`{"to":"`+owner+`","from":"`+other+`","body":{"decision":"wait"}}`), &input); err != nil {
		t.Fatal(err)
	}
	created, err := module.send(ctx, input, nil)
	if err != nil {
		t.Fatal(err)
	}
	message := created.(SendOutput).Message
	if message.FromRef != owner {
		t.Fatalf("forged from field changed sender: got %q want %q", message.FromRef, owner)
	}

	if _, err := module.send(ctx, SendInput{To: other, Body: map[string]any{"decision": "wait"}}, nil); errorCode(err) != errs.Precondition {
		t.Fatalf("cross-principal send error = %v", err)
	}
	otherModule := provision(t, db, other)
	listed, err := otherModule.list(ctx, ListInput{Limit: 50}, nil)
	if err != nil || len(listed.(ListOutput).Messages) != 0 {
		t.Fatalf("other principal saw owner's inbox: result=%+v err=%v", listed, err)
	}
	if _, err := otherModule.ack(ctx, AckInput{Message: message.ID}, nil); errorCode(err) != errs.NotFound {
		t.Fatalf("other principal ack error = %v", err)
	}
}

func TestMigrationFailureRollsBackSchema(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t, filepath.Join(t.TempDir(), "inbox.db"))
	if _, err := db.ExecContext(ctx, `CREATE TABLE p_inbox_receipt (id TEXT)`); err != nil {
		t.Fatal(err)
	}
	module := &Module{}
	h := &testHost{store: testStore{db: db}, principal: string(ids.NewPrincipal())}
	if err := module.Provision(ctx, h); err == nil {
		t.Fatal("Provision succeeded despite conflicting receipt table")
	}
	for _, name := range []string{"p_inbox_schema_version", "p_inbox_message"} {
		var count int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?`, name).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("failed migration left table %s behind", name)
		}
	}
}

func openTestDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	u := &url.URL{Scheme: "file", Path: filepath.ToSlash(path)}
	query := u.Query()
	query.Add("_pragma", "foreign_keys(ON)")
	u.RawQuery = query.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func provision(t *testing.T, db *sql.DB, principal string) *Module {
	t.Helper()
	module := &Module{}
	h := &testHost{store: testStore{db: db}, principal: principal}
	if err := module.Provision(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	return module
}

func errorCode(err error) errs.Code {
	var value *errs.Error
	if errors.As(err, &value) {
		return value.Code
	}
	return ""
}

type testHost struct {
	store       host.Store
	principal   string
	agentThread string
	call        func(context.Context, op.Request) op.Result
	resources   host.ResourceReader
}

func (*testHost) RegisterOp(op.Def) error       { return nil }
func (*testHost) ProvideRole(string, any) error { return nil }
func (*testHost) AddGate(host.Gate) error       { return nil }
func (h *testHost) Call(ctx context.Context, req op.Request) op.Result {
	if h.call == nil {
		return op.Result{}
	}
	return h.call(ctx, req)
}
func (h *testHost) Principal(context.Context) (string, error) { return h.principal, nil }
func (h *testHost) Caller(context.Context) (host.CallerInfo, error) {
	return host.CallerInfo{Principal: h.principal, Client: "cli_fixture", AgentThread: h.agentThread}, nil
}
func (*testHost) Role(string) (any, error)             { return nil, nil }
func (*testHost) Roles(string) ([]host.RoleRef, error) { return nil, nil }
func (h *testHost) Store() host.Store                  { return h.store }
func (h *testHost) Resources() host.ResourceReader     { return h.resources }
func (*testHost) Events() host.Emitter                 { return testEmitter{} }
func (*testHost) Lease(context.Context, string, time.Duration) (host.Lease, error) {
	return nil, nil
}
func (*testHost) Secrets() host.SecretReader { return nil }
func (*testHost) Config(any) error           { return nil }

type testEmitter struct{}

func (testEmitter) Emit(context.Context, event.Event) error { return nil }

type testStore struct{ db *sql.DB }

func (s testStore) DB() *sql.DB { return s.db }
func (s testStore) Tx(ctx context.Context, fn func(host.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(testTx{tx: tx}); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

type testTx struct{ tx *sql.Tx }

func (t testTx) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return t.tx.ExecContext(ctx, query, args...)
}
func (t testTx) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return t.tx.QueryContext(ctx, query, args...)
}
func (t testTx) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return t.tx.QueryRowContext(ctx, query, args...)
}
func (testTx) Emit(context.Context, event.Event) error { return nil }
