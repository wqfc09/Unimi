package authz

import (
	"encoding/json"
	"testing"

	"github.com/wqfc09/unimi/core/contract/op"
)

func TestTokenSessionScopesClientAndRevocation(t *testing.T) {
	f, tokens, owner := tokenFixture(t)
	a := issueFixtureToken(t, tokens, owner, "session-a", "ws_a", op.RiskRead, op.RiskWrite)
	b := issueFixtureToken(t, tokens, owner, "session-b", "ws_a", op.RiskRead)
	aCtx, bCtx := tokenContext(t, tokens, a.Key), tokenContext(t, tokens, b.Key)
	sessions := NewSessions(f.state, "node_self")
	input := SessionStartInput{Workspace: "ws_a", ExternalRef: "one"}
	session, err := sessions.Start(aCtx, input)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = sessions.Resolve(bCtx, session.ID); err == nil {
		t.Fatal("another client read session")
	}
	if _, err = sessions.End(bCtx, session.ID); err == nil {
		t.Fatal("another client ended session")
	}
	for _, in := range []SessionStartInput{{Workspace: "ws_b"}, {}} {
		if _, err := sessions.Start(aCtx, in); err == nil {
			t.Fatal("session exceeded token scope")
		}
	}
	if _, err = f.state.DB().Exec(`UPDATE authz_client SET run_profile='read_only' WHERE id=?`, a.Client.ID); err != nil {
		t.Fatal(err)
	}
	for _, profile := range []string{"read_only", "default"} {
		if _, err = f.state.DB().Exec(`UPDATE authz_client SET run_profile=? WHERE id=?`, profile, a.Client.ID); err != nil {
			t.Fatal(err)
		}
		retry, e := sessions.Start(aCtx, input)
		if e != nil || retry.ID != session.ID {
			t.Fatalf("reuse: %+v %v", retry, e)
		}
		var raw string
		if e = f.state.DB().QueryRow(`SELECT scopes FROM authz_session WHERE id=?`, session.ID).Scan(&raw); e != nil {
			t.Fatal(e)
		}
		var scopes []TokenScope
		if e = json.Unmarshal([]byte(raw), &scopes); e != nil {
			t.Fatal(e)
		}
		if len(scopes) != 1 || scopes[0].Workspace != "ws_a" || len(scopes[0].Risk) != 1 || scopes[0].Risk[0] != op.RiskRead {
			t.Fatalf("session widened or did not narrow: %s", raw)
		}
	}
	if err = tokens.Revoke(owner, a.Client.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = sessions.Resolve(aCtx, session.ID); err == nil {
		t.Fatal("cached revoked token resolved session")
	}
	if _, err = sessions.End(aCtx, session.ID); err == nil {
		t.Fatal("cached revoked token ended session")
	}
	if _, err = sessions.Start(aCtx, input); err == nil {
		t.Fatal("cached revoked token reused session")
	}
	if _, err = sessions.Start(bCtx, input); err != nil {
		t.Fatal("other client was revoked", err)
	}
}
