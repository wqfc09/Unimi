package authz

import (
	"context"
	"testing"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/core/store"
)

func TestSessionReuseEndAndPersistentOwner(t *testing.T) {
	f := newDelegationFixture(t)
	if _, err := f.state.DB().Exec(`INSERT INTO authz_client(id,principal,label,auth_kind,created_at) VALUES('cli_session','prn_owner','test','local',1)`); err != nil {
		t.Fatal(err)
	}
	ctx := WithPrincipal(context.Background(), Principal{ID: "prn_owner", Client: "cli_session", Access: Access{Owner: true}})
	manager := NewSessions(f.state, "node_self")
	in := SessionStartInput{Workspace: "ws_a", ExternalRef: "conversation-1"}
	first, err := manager.Start(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	retry, err := manager.Start(ctx, in)
	if err != nil || retry.ID != first.ID {
		t.Fatalf("session was duplicated: %+v %v", retry, err)
	}
	other := WithPrincipal(context.Background(), Principal{ID: "prn_other", Access: Access{Owner: true}})
	if _, err := manager.Resolve(other, first.ID); errs.Normalize(err) == nil || errs.Normalize(err).Code != errs.NotFound {
		t.Fatalf("foreign session disclosed: %v", err)
	}
	if _, err := manager.End(other, first.ID); errs.Normalize(err) == nil || errs.Normalize(err).Code != errs.NotFound {
		t.Fatalf("foreign session ended: %v", err)
	}
	ended, err := manager.End(ctx, first.ID)
	if err != nil || ended.EndedAt == nil {
		t.Fatalf("end failed: %+v %v", ended, err)
	}
	again, err := manager.End(ctx, first.ID)
	if err != nil || again.EndedAt == nil || *again.EndedAt != *ended.EndedAt {
		t.Fatalf("end not idempotent: %+v %v", again, err)
	}
	if err := f.state.Close(); err != nil {
		t.Fatal(err)
	}
	f.state, err = store.Open(ctx, f.path, "node_self")
	if err != nil {
		t.Fatal(err)
	}
	manager = NewSessions(f.state, "node_self")
	history, err := manager.Resolve(ctx, first.ID)
	if err != nil || history.Workspace != "ws_a" || history.EndedAt == nil {
		t.Fatalf("history lost: %+v %v", history, err)
	}
	next, err := manager.Start(ctx, in)
	if err != nil || next.ID == first.ID {
		t.Fatalf("ended session reused: %+v %v", next, err)
	}
	if _, err := f.state.DB().Exec(`UPDATE authz_client SET revoked_at=1 WHERE id='cli_session'`); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Start(ctx, in); errs.Normalize(err) == nil || errs.Normalize(err).Code != errs.PermissionDenied {
		t.Fatalf("revoked client started session: %v", err)
	}
}
