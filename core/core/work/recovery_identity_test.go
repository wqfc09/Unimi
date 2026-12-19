package work

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/store"
)

func TestRecoveryGroupsPersistedPrincipalsWithoutBorrowingStartupIdentity(t *testing.T) {
	ctx := context.Background()
	state, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"), "node_test")
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	for _, principal := range []string{"prn_a", "prn_b"} {
		if _, err := state.DB().Exec(`INSERT INTO authz_principal(id,label,is_owner,created_at) VALUES(?,?,1,1)`, principal, principal); err != nil {
			t.Fatal(err)
		}
	}
	for index, principal := range []string{"prn_a", "prn_a", "prn_b", "", "prn_removed"} {
		record := insertRecoverable(t, state, "echo", "")
		if _, err := state.DB().Exec(`UPDATE work SET principal=? WHERE id=?`, principal, record.ID); err != nil {
			t.Fatal(index, err)
		}
	}
	seen := map[string]int{}
	reconciler := reconcileFunc(func(ctx context.Context, records []host.WorkRecord) ([]host.Observation, error) {
		principal := authz.Identity(ctx)
		if principal.ID == "prn_startup" || principal.Client != "" || principal.TokenHash != "" || principal.ViaNode != "" {
			t.Fatal("startup credentials leaked into recovery")
		}
		if principal.ID != "" && !principal.Access.ReadOnly {
			t.Fatal("observation received write authority")
		}
		seen[principal.ID] += len(records)
		for _, record := range records {
			if record.Principal != principal.ID {
				t.Fatal("mixed principals in one recovery context")
			}
		}
		return nil, nil
	})
	startup := authz.WithPrincipal(ctx, authz.Principal{ID: "prn_startup", Client: "cli_startup", TokenHash: "fake-token-hash", Access: authz.Access{Owner: true}})
	manager := New(state)
	if err := manager.Recover(startup, map[string]host.Reconciler{"echo": reconciler}); err == nil {
		t.Fatal("missing principal did not report reconciliation failure")
	}
	if len(seen) != 3 || seen["prn_a"] != 2 || seen["prn_b"] != 1 || seen[""] != 1 {
		t.Fatalf("unexpected grouping: %+v", seen)
	}
	records, err := manager.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range records {
		if record.State != string(Unknown) {
			t.Fatal("missing observation did not stay unknown")
		}
	}
}
