package files

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/oklog/ulid/v2"
	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/roles/snapshot"
	_ "modernc.org/sqlite"
)

func TestPrivateCheckoutSuccessRepeatAndRelease(t *testing.T) {
	f := newCheckoutFixture(t)
	w := &checkoutWork{}
	r, err := f.manager.Checkout(context.Background(), f.request, w)
	if err != nil {
		t.Fatal(err)
	}
	if r.Method != "restic_restore" || r.Location != "fixture" || r.Freshness != "available" || r.Path != filepath.Join(f.config.Root, f.request.ID) || f.snapshots.restores != 1 || len(w.intents) != 1 || len(w.outcomes) != 1 {
		t.Fatalf("unexpected checkout receipt: %+v, work=%+v, restores=%d", r, w, f.snapshots.restores)
	}
	if w.intents[0].Snapshot != f.request.Snapshot || w.intents[0].ID != f.request.ID {
		t.Fatalf("original work intent lost fixed snapshot or co ID: %+v", w.intents)
	}
	f.manager = f.reopen(t)
	f.snapshots.listErr = errors.New("store is now offline")
	if again, err := f.manager.Checkout(context.Background(), f.request, w); err != nil || again.Path != r.Path || f.snapshots.restores != 1 || len(w.intents) != 1 {
		t.Fatalf("persistent success did not reuse original copy: %+v %v", again, err)
	}
	other := f.request
	other.Requester = string(ids.NewThread())
	if _, err := f.manager.Checkout(context.Background(), other, w); requireCode(t, err, errs.Conflict).Reason != "checkout_owner_mismatch" {
		t.Fatal(err)
	}
	if err := f.manager.Release(context.Background(), other); requireCode(t, err, errs.Conflict).Reason != "checkout_owner_mismatch" {
		t.Fatal(err)
	}
	if err := f.manager.Release(context.Background(), f.request); err != nil {
		t.Fatal(err)
	}
	if err := f.manager.Release(context.Background(), f.request); err != nil {
		t.Fatal(err)
	}
	if _, err := f.manager.Checkout(context.Background(), f.request, w); requireCode(t, err, errs.Precondition).Reason != "checkout_released" {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(r.Path, "restored.txt"))
	if err != nil || string(data) != f.request.Snapshot {
		t.Fatalf("release removed or changed copy: %q %v", data, err)
	}
	data, err = os.ReadFile(filepath.Join(f.config.SourceRoots[0], "original.txt"))
	if err != nil || string(data) != "user source" {
		t.Fatalf("user source changed: %q %v", data, err)
	}
}

func TestPrivateCheckoutUnconfirmedDoesNotRetry(t *testing.T) {
	for _, failure := range []string{"restore_interrupted", "outcome_unwritten", "checkout_unwritten"} {
		t.Run(failure, func(t *testing.T) {
			f := newCheckoutFixture(t)
			w := &checkoutWork{}
			switch failure {
			case "restore_interrupted":
				f.snapshots.restoreErr = context.Canceled
			case "outcome_unwritten":
				w.outcomeErr = errors.New("work persistence interrupted")
			case "checkout_unwritten":
				if _, err := f.store.DB().Exec(`CREATE TRIGGER reject_success BEFORE UPDATE OF method ON p_filesystem_checkout BEGIN SELECT RAISE(ABORT, 'fixture persistence failure'); END`); err != nil {
					t.Fatal(err)
				}
			}
			_, err := f.manager.Checkout(context.Background(), f.request, w)
			requireCode(t, err, errs.UnknownOutcome)
			f.manager = f.reopen(t)
			if _, err := f.manager.Checkout(context.Background(), f.request, &checkoutWork{}); requireCode(t, err, errs.UnknownOutcome).Reason != "checkout_restore_unconfirmed" {
				t.Fatal(err)
			}
			if f.snapshots.restores != 1 {
				t.Fatalf("unconfirmed restore retried %d times", f.snapshots.restores)
			}
			var method string
			if err := f.store.DB().QueryRow(`SELECT method FROM p_filesystem_checkout WHERE id=?`, f.request.ID).Scan(&method); err != nil || method != "blocked" {
				t.Fatalf("unconfirmed checkout was marked successful: %s %v", method, err)
			}
			if _, err := os.Stat(filepath.Join(f.config.Root, f.request.ID, "restored.txt")); err != nil {
				t.Fatal("partial copy was removed:", err)
			}
		})
	}
}

func TestPrivateCheckoutBoundariesAndExactSnapshot(t *testing.T) {
	f := newCheckoutFixture(t)
	bad := f.config
	bad.Root = f.config.SourceRoots[0]
	if _, err := NewCheckoutManager(context.Background(), f.store, f.snapshots, checkoutResources{}, bad); requireCode(t, err, errs.Precondition).Reason != "checkout_source_overlap" {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "source-alias")
	if err := os.Symlink(f.config.SourceRoots[0], alias); err != nil {
		t.Fatal(err)
	}
	bad.Root = alias
	if _, err := NewCheckoutManager(context.Background(), f.store, f.snapshots, checkoutResources{}, bad); requireCode(t, err, errs.Precondition).Reason != "checkout_source_overlap" {
		t.Fatal(err)
	}
	f.snapshots.available = []snapshot.SnapInfo{{Snapshot: "S-0002"}}
	if _, err := f.manager.Checkout(context.Background(), f.request, &checkoutWork{}); requireCode(t, err, errs.NotFound).Reason != "checkout_snapshot_not_found" {
		t.Fatal(err)
	}
	f.snapshots.available = []snapshot.SnapInfo{{Snapshot: f.request.Snapshot}}
	m, err := NewCheckoutManager(context.Background(), f.store, f.snapshots, checkoutResources{snapshotWorkspace: "ws_other"}, f.config)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Checkout(context.Background(), f.request, &checkoutWork{}); requireCode(t, err, errs.Precondition).Reason != "checkout_snapshot_unavailable" {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(f.config.Root, f.request.ID), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := f.manager.Checkout(context.Background(), f.request, &checkoutWork{}); requireCode(t, err, errs.Conflict).Reason != "checkout_path_exists" {
		t.Fatal(err)
	}
	if f.snapshots.restores != 0 {
		t.Fatal("boundary failures invoked restore")
	}
}

func TestPublicCheckoutRetryValidatesExistingCopy(t *testing.T) {
	f := newCheckoutFixture(t)
	f.manager.requester = func(context.Context) (string, error) { return f.request.Requester, nil }
	f.bindSnapshotRevision(t)
	if _, err := f.manager.Checkout(context.Background(), f.request, &checkoutWork{}); err != nil {
		t.Fatal(err)
	}
	definition := f.manager.Definitions()[0]
	args := WorkspaceCheckoutInput{Workspace: f.request.Workspace, Snapshot: f.request.Snapshot}
	receipt, err := definition.Handler(context.Background(), args, &checkoutWork{})
	if err != nil {
		t.Fatal(err)
	}
	public, ok := receipt.(CheckoutRecord)
	if !ok || public.Path != "" || public.PathRef != f.request.ID {
		t.Fatalf("public retry leaked or lost opaque path: %#v", receipt)
	}
	if err := os.RemoveAll(filepath.Join(f.config.Root, f.request.ID)); err != nil {
		t.Fatal(err)
	}
	if _, err := definition.Handler(context.Background(), args, &checkoutWork{}); requireCode(t, err, errs.Unavailable).Reason != "checkout_copy_unavailable" {
		t.Fatal(err)
	}
}

type checkoutFixture struct {
	manager   *CheckoutManager
	store     checkoutStore
	snapshots *checkoutSnapshots
	config    CheckoutConfig
	request   CheckoutRequest
}

func newCheckoutFixture(t *testing.T) checkoutFixture {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "checkout.db"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	config := CheckoutConfig{Root: t.TempDir(), SourceRoots: []string{t.TempDir()}}
	for _, path := range append([]string{config.Root}, config.SourceRoots...) {
		if err := os.Chmod(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	config.Root, err = filepath.EvalSymlinks(config.Root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(config.SourceRoots[0], "original.txt"), []byte("user source"), 0600); err != nil {
		t.Fatal(err)
	}
	f := checkoutFixture{store: checkoutStore{db}, config: config, request: CheckoutRequest{ID: "co_" + ulid.Make().String(), Workspace: "ws_fixture", Snapshot: "S-0001", Requester: string(ids.NewThread())}, snapshots: &checkoutSnapshots{available: []snapshot.SnapInfo{{Snapshot: "S-0001"}, {Snapshot: "S-0002"}}}}
	f.manager = f.reopen(t)
	return f
}

func (f checkoutFixture) reopen(t *testing.T) *CheckoutManager {
	t.Helper()
	m, err := NewCheckoutManager(context.Background(), f.store, f.snapshots, checkoutResources{}, f.config)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func (f checkoutFixture) bindSnapshotRevision(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "restored.txt"), []byte(f.request.Snapshot), 0600); err != nil {
		t.Fatal(err)
	}
	revision, err := snapshot.ContentRevision(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	f.manager.resources = checkoutResources{snapshotRevision: &revision, workspaceVersion: 1}
	f.manager.sourceRevision = func(context.Context, string) (string, error) { return revision, nil }
	return revision
}

type checkoutStore struct{ db *sql.DB }

func (s checkoutStore) DB() *sql.DB { return s.db }
func (s checkoutStore) Tx(ctx context.Context, fn func(host.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(checkoutTx{tx}); err != nil {
		return err
	}
	return tx.Commit()
}

type checkoutTx struct{ *sql.Tx }

func (checkoutTx) Emit(context.Context, event.Event) error { return errors.New("unexpected emit") }

type checkoutResources struct {
	snapshotWorkspace string
	snapshotRevision  *string
	workspaceVersion  int64
}

func (r checkoutResources) Get(_ context.Context, ref host.ResourceRef) (host.Resource, error) {
	var data any = host.WorkspaceData{State: "active"}
	if ref.Kind == string(ids.KindSnapshot) {
		workspace := ref.Workspace
		if r.snapshotWorkspace != "" {
			workspace = r.snapshotWorkspace
		}
		data = host.SnapshotData{Workspace: workspace, SourceRevision: r.snapshotRevision}
	}
	encoded, err := json.Marshal(data)
	return host.Resource{ID: ref.ID, Kind: ref.Kind, Data: encoded, Version: r.workspaceVersion}, err
}

type checkoutSnapshots struct {
	snapshot.Store
	available  []snapshot.SnapInfo
	listErr    error
	restoreErr error
	restoreID  string
	restores   int
}

func (*checkoutSnapshots) Location() string { return "fixture" }
func (s *checkoutSnapshots) List(context.Context, string) ([]snapshot.SnapInfo, error) {
	return s.available, s.listErr
}
func (s *checkoutSnapshots) Restore(_ context.Context, _, id, dst string, _ host.WorkHandle) error {
	s.restores++
	if s.restoreID != "" {
		id = s.restoreID
	}
	if err := os.WriteFile(filepath.Join(dst, "restored.txt"), []byte(id), 0600); err != nil {
		return err
	}
	return s.restoreErr
}

type checkoutWork struct {
	intents    []CheckoutRecord
	outcomes   []error
	outcomeErr error
}

func (*checkoutWork) ID() ids.WorkID               { return "w_fixture" }
func (*checkoutWork) Stage(string, *host.Progress) {}
func (*checkoutWork) Cancelled() <-chan struct{}   { return nil }
func (w *checkoutWork) Intent(_ string, data any) (host.AttemptID, error) {
	w.intents = append(w.intents, data.(CheckoutRecord))
	return "att_fixture", nil
}
func (w *checkoutWork) Outcome(_ host.AttemptID, _ any, err error) error {
	w.outcomes = append(w.outcomes, err)
	return w.outcomeErr
}
