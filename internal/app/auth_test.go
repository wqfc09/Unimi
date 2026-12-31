package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/store"
)

type authenticatorFunc func(*http.Request) (authz.Principal, error)

func (f authenticatorFunc) Authenticate(r *http.Request) (authz.Principal, error) { return f(r) }

func TestInvokeHandlerAuthenticatesEachRequest(t *testing.T) {
	owner := authz.Principal{ID: string(ids.NewPrincipal()), Client: string(ids.NewClient()), Access: authz.Access{Owner: true}}
	reader := authz.Principal{ID: string(ids.NewPrincipal()), Client: string(ids.NewClient()), Access: authz.Access{ReadOnly: true}}
	identities := map[string]authz.Principal{"owner-token": owner, "reader-token": reader, "empty": {}, "malformed": {ID: "prn_bad"}, "wrong-kind": {ID: "node_local"}}
	authenticator := authenticatorFunc(func(r *http.Request) (authz.Principal, error) {
		p, ok := identities[r.Header.Get("Authorization")]
		if !ok {
			return authz.Principal{}, errors.New("bad credential")
		}
		return p, nil
	})
	var calls int
	handler := invokeHandler(authenticator, func(ctx context.Context, _ op.Request) op.Result {
		calls++
		return op.Result{Data: authz.Identity(ctx)}
	})
	for _, token := range []string{"owner-token", "reader-token", "owner-token"} {
		request := httptest.NewRequest(http.MethodPost, "/invoke", strings.NewReader(`{"name":"hub.overview","principal":"`+owner.ID+`","owner":true,"access":{"owner":true}}`))
		request.Header.Set("Authorization", token)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		var result struct{ Data authz.Principal }
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if response.Code != http.StatusOK || result.Data != identities[token] {
			t.Fatalf("request identity leaked or accepted forged JSON: status=%d identity=%+v", response.Code, result.Data)
		}
	}
	for _, token := range []string{"missing", "empty", "malformed", "wrong-kind"} {
		request := httptest.NewRequest(http.MethodPost, "/invoke", strings.NewReader(`{"name":"hub.overview","owner":true}`))
		request.Header.Set("Authorization", token)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code == http.StatusOK || calls != 3 {
			t.Fatalf("authentication failure dispatched: token=%s status=%d calls=%d", token, response.Code, calls)
		}
	}
}

func TestLocalAuthenticatorPreservesClientAndRefreshesAccess(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	path := filepath.Join(home, "state", "unimi.db")
	state, err := store.Open(ctx, path, "node_auth")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = state.Close() })
	authenticator, err := NewLocalAuthenticator(ctx, state, "node_auth")
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/invoke", nil)
	original, err := authenticator.Authenticate(request)
	if err != nil || !original.Access.Owner || original.Access.ReadOnly || original.Client == "" {
		t.Fatalf("new Home bootstrap: %+v %v", original, err)
	}
	second := string(ids.NewPrincipal())
	if _, err := state.DB().ExecContext(ctx, `INSERT INTO authz_principal(id,label,is_owner,created_at) VALUES(?,?,1,0)`, second, "另一个用户"); err != nil {
		t.Fatal(err)
	}
	if err := state.Close(); err != nil {
		t.Fatal(err)
	}
	state, err = store.Open(ctx, path, "node_auth")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewLocalAuthenticator(ctx, state, "node_auth"); err == nil {
		t.Fatal("existing client bypassed ambiguous ownership")
	}
	if _, err := state.DB().ExecContext(ctx, `UPDATE authz_principal SET is_owner=0 WHERE id=?`, second); err != nil {
		t.Fatal(err)
	}
	authenticator, err = NewLocalAuthenticator(ctx, state, "node_auth")
	if err != nil {
		t.Fatal(err)
	}
	afterRestart, err := authenticator.Authenticate(request)
	if err != nil || afterRestart != original {
		t.Fatalf("restart changed existing binding: %+v %v", afterRestart, err)
	}
	if _, err := state.DB().ExecContext(ctx, `UPDATE authz_client SET run_profile='read_only' WHERE id=?`, original.Client); err != nil {
		t.Fatal(err)
	}
	updated, err := authenticator.Authenticate(request)
	if err != nil || updated.ID != original.ID || updated.Client != original.Client || !updated.Access.Owner || !updated.Access.ReadOnly {
		t.Fatalf("cached or incorrect access: %+v %v", updated, err)
	}
	if _, err := state.DB().ExecContext(ctx, `UPDATE authz_client SET revoked_at=1 WHERE id=?`, original.Client); err != nil {
		t.Fatal(err)
	}
	if _, err := authenticator.Authenticate(request); err == nil {
		t.Fatal("revoked client authenticated")
	}
	if _, err := NewLocalAuthenticator(ctx, state, "node_auth"); err == nil {
		t.Fatal("revoked client revived on startup")
	}
	if _, err := state.DB().ExecContext(ctx, `UPDATE authz_principal SET is_owner=0 WHERE id=?`, original.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := state.DB().ExecContext(ctx, `UPDATE authz_client SET revoked_at=NULL WHERE id=?`, original.Client); err != nil {
		t.Fatal(err)
	}
	if _, err := authenticator.Authenticate(request); err == nil {
		t.Fatal("demoted local client authenticated without a grant")
	}
	var clients int
	if err := state.DB().QueryRowContext(ctx, `SELECT count(*) FROM authz_client`).Scan(&clients); err != nil || clients != 1 {
		t.Fatalf("revocation created a replacement client: count=%d err=%v", clients, err)
	}
}

func TestLocalAuthenticatorBootstrapRequiresUnambiguousBinding(t *testing.T) {
	for _, scenario := range []string{"multiple-owners", "non-owner-only", "unique-owner", "duplicate-clients"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			state, err := store.Open(ctx, filepath.Join(t.TempDir(), "state", "unimi.db"), "node_auth")
			if err != nil {
				t.Fatal(err)
			}
			defer state.Close()
			first := string(ids.NewPrincipal())
			owner := scenario != "non-owner-only"
			if _, err := state.DB().ExecContext(ctx, `INSERT INTO authz_principal(id,label,is_owner,created_at) VALUES(?,?,?,1)`, first, "现有用户", owner); err != nil {
				t.Fatal(err)
			}
			principals, clients := 1, 0
			if scenario == "multiple-owners" {
				if _, err := state.DB().ExecContext(ctx, `INSERT INTO authz_principal(id,label,is_owner,created_at) VALUES(?,?,1,2)`, string(ids.NewPrincipal()), "第二个主人"); err != nil {
					t.Fatal(err)
				}
				principals++
			}
			if scenario == "duplicate-clients" {
				for range 2 {
					if _, err := state.DB().ExecContext(ctx, `INSERT INTO authz_client(id,principal,label,auth_kind,created_at) VALUES(?,?,'unimi-cli@node_auth','local',1)`, string(ids.NewClient()), first); err != nil {
						t.Fatal(err)
					}
					clients++
				}
			}
			authenticator, err := NewLocalAuthenticator(ctx, state, "node_auth")
			if scenario == "unique-owner" {
				if err != nil {
					t.Fatal(err)
				}
				p, err := authenticator.Authenticate(httptest.NewRequest(http.MethodPost, "/invoke", nil))
				if err != nil || p.ID != first {
					t.Fatalf("existing owner was not bound: %+v %v", p, err)
				}
				clients++
			} else if err == nil {
				t.Fatal("ambiguous identity accepted")
			}
			var gotPrincipals, gotOwners, gotClients int
			if err := state.DB().QueryRowContext(ctx, `SELECT count(*),count(CASE WHEN is_owner=1 THEN 1 END) FROM authz_principal`).Scan(&gotPrincipals, &gotOwners); err != nil {
				t.Fatal(err)
			}
			if err := state.DB().QueryRowContext(ctx, `SELECT count(*) FROM authz_client`).Scan(&gotClients); err != nil {
				t.Fatal(err)
			}
			if gotPrincipals != principals || gotClients != clients || (scenario == "non-owner-only" && gotOwners != 0) {
				t.Fatalf("startup changed identity records: principals=%d clients=%d owners=%d", gotPrincipals, gotClients, gotOwners)
			}
		})
	}
}
