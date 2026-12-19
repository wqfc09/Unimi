package oauth

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/contract/host"
	_ "modernc.org/sqlite"
)

type oauthTestStore struct{ db *sql.DB }

func (s oauthTestStore) DB() *sql.DB { return s.db }
func (s oauthTestStore) Tx(ctx context.Context, fn func(host.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(oauthTestTx{tx}); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

type oauthTestTx struct{ tx *sql.Tx }

func (t oauthTestTx) ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error) {
	return t.tx.ExecContext(ctx, q, args...)
}
func (t oauthTestTx) QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	return t.tx.QueryContext(ctx, q, args...)
}
func (t oauthTestTx) QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row {
	return t.tx.QueryRowContext(ctx, q, args...)
}
func (oauthTestTx) Emit(context.Context, event.Event) error { return nil }

func TestPersistentOAuthCodeRefreshSurviveRestart(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store := oauthTestStore{db}
	cfg := ServerConfig{Issuer: "http://127.0.0.1:9000", Resource: "http://127.0.0.1:9000/mcp"}
	client := Client{ID: "chat-client", RedirectURIs: []string{"https://client.example/callback"}, Scopes: []string{"mcp", "offline_access"}}
	s, err := NewPersistentServer(ctx, store, cfg, []Client{client})
	if err != nil {
		t.Fatal(err)
	}
	pkce, err := NewPKCE()
	if err != nil {
		t.Fatal(err)
	}
	req := AuthorizationRequest{ClientID: client.ID, RedirectURI: client.RedirectURIs[0], Resource: cfg.Resource, Scope: []string{"mcp", "offline_access"}, State: "state", CodeChallenge: pkce.Challenge, CodeChallengeMethod: "S256"}
	issued, err := s.IssueCode(ctx, req, "principal", "browser-client")
	if err != nil {
		t.Fatal(err)
	}
	var rawCode int
	if err := db.QueryRow(`SELECT count(*) FROM p_oauth_code WHERE code_hash=?`, issued.Code).Scan(&rawCode); err != nil || rawCode != 0 {
		t.Fatal("raw code was persisted")
	}
	form := url.Values{"grant_type": {"authorization_code"}, "client_id": {client.ID}, "code": {issued.Code}, "redirect_uri": {req.RedirectURI}, "code_verifier": {pkce.Verifier}}
	wrongVerifier := "wrong-verifier-that-is-long-enough-to-fail-pkce-validation-123456"
	if _, err := s.exchangeCode(ctx, persistentTokenRequest{ClientID: client.ID, Code: issued.Code, RedirectURI: req.RedirectURI, Verifier: wrongVerifier, Resource: cfg.Resource}); err == nil {
		t.Fatal("wrong verifier accepted")
	}
	response := postOAuth(t, s, "/oauth/token", form)
	if response.AccessToken == "" || response.RefreshToken == "" {
		t.Fatalf("missing tokens: %+v", response)
	}
	var rawAccess int
	if err := db.QueryRow(`SELECT count(*) FROM p_oauth_access WHERE token_hash=?`, response.AccessToken).Scan(&rawAccess); err != nil || rawAccess != 0 {
		t.Fatal("raw access token was persisted")
	}
	if info, err := s.ValidateMCPAccessToken(ctx, response.AccessToken, cfg.Resource); err != nil || info.Subject != "principal" || info.DelegatingClient != "browser-client" {
		t.Fatalf("token identity: %+v %v", info, err)
	}
	s, err = NewPersistentServer(ctx, store, cfg, []Client{client})
	if err != nil {
		t.Fatal(err)
	}
	rotated := postOAuth(t, s, "/oauth/token", url.Values{"grant_type": {"refresh_token"}, "client_id": {client.ID}, "refresh_token": {response.RefreshToken}})
	if rotated.AccessToken == "" || rotated.RefreshToken == "" || rotated.RefreshToken == response.RefreshToken {
		t.Fatalf("refresh did not rotate: %+v", rotated)
	}
	if _, err := s.exchangeRefresh(ctx, persistentTokenRequest{ClientID: client.ID, RefreshToken: response.RefreshToken, Resource: cfg.Resource}); err == nil {
		t.Fatal("reused refresh token accepted")
	}
	if _, err := s.ValidateMCPAccessToken(ctx, rotated.AccessToken, cfg.Resource); err == nil {
		t.Fatal("refresh token reuse did not revoke the grant")
	}
	if _, err := s.ValidateMCPAccessToken(ctx, response.AccessToken, "http://127.0.0.1:9000/other"); err == nil {
		t.Fatal("wrong resource accepted")
	}
}

func TestPersistentOAuthDisableThenReconfigureRevokesOldGrant(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store := oauthTestStore{db}
	cfg := ServerConfig{Issuer: "http://127.0.0.1:9001", Resource: "http://127.0.0.1:9001/mcp"}
	client := Client{ID: "chat-client", RedirectURIs: []string{"https://client.example/callback"}, Scopes: []string{"mcp", "offline_access"}}
	s, err := NewPersistentServer(ctx, store, cfg, []Client{client})
	if err != nil {
		t.Fatal(err)
	}
	pkce, err := NewPKCE()
	if err != nil {
		t.Fatal(err)
	}
	code, err := s.IssueCode(ctx, AuthorizationRequest{ClientID: client.ID, RedirectURI: client.RedirectURIs[0], Resource: cfg.Resource, Scope: []string{"mcp", "offline_access"}, State: "state", CodeChallenge: pkce.Challenge, CodeChallengeMethod: "S256"}, "principal", "browser")
	if err != nil {
		t.Fatal(err)
	}
	token := postOAuth(t, s, "/oauth/token", url.Values{"grant_type": {"authorization_code"}, "client_id": {client.ID}, "code": {code.Code}, "redirect_uri": {client.RedirectURIs[0]}, "code_verifier": {pkce.Verifier}})
	if err := DisablePersistentClients(ctx, store); err != nil {
		t.Fatal(err)
	}
	s, err = NewPersistentServer(ctx, store, cfg, []Client{client})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ValidateMCPAccessToken(ctx, token.AccessToken, cfg.Resource); err == nil {
		t.Fatal("old access token survived client removal and reconfiguration")
	}
	if _, err := s.exchangeRefresh(ctx, persistentTokenRequest{ClientID: client.ID, RefreshToken: token.RefreshToken, Resource: cfg.Resource}); err == nil {
		t.Fatal("old refresh token survived client removal and reconfiguration")
	}
}

func TestPersistentOAuthConcurrentCodeExchangeOnlySucceedsOnce(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	store := oauthTestStore{db}
	cfg := ServerConfig{Issuer: "http://127.0.0.1:9002", Resource: "http://127.0.0.1:9002/mcp"}
	client := Client{ID: "c", RedirectURIs: []string{"https://client.example/cb"}, Scopes: []string{"mcp"}}
	s, err := NewPersistentServer(ctx, store, cfg, []Client{client})
	if err != nil {
		t.Fatal(err)
	}
	pkce, err := NewPKCE()
	if err != nil {
		t.Fatal(err)
	}
	issued, err := s.IssueCode(ctx, AuthorizationRequest{ClientID: client.ID, RedirectURI: client.RedirectURIs[0], Resource: cfg.Resource, State: "state", CodeChallenge: pkce.Challenge, CodeChallengeMethod: "S256"}, "p", "b")
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	for range 2 {
		go func() {
			<-start
			_, err := s.exchangeCode(ctx, persistentTokenRequest{ClientID: client.ID, Code: issued.Code, RedirectURI: client.RedirectURIs[0], Verifier: pkce.Verifier, Resource: cfg.Resource})
			results <- err
		}()
	}
	close(start)
	successes := 0
	for range 2 {
		if <-results == nil {
			successes++
		}
	}
	if successes != 1 {
		t.Fatalf("expected exactly one code exchange, got %d", successes)
	}
}

func TestPersistentOAuthGrantListAndOwnerRevocation(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store := oauthTestStore{db}
	cfg := ServerConfig{Issuer: "http://127.0.0.1:9003", Resource: "http://127.0.0.1:9003/mcp"}
	client := Client{ID: "shared-client", Label: "Chat App", RedirectURIs: []string{"https://client.example/cb"}, Scopes: []string{"mcp", "offline_access"}}
	s, err := NewPersistentServer(ctx, store, cfg, []Client{client})
	if err != nil {
		t.Fatal(err)
	}
	ownerA := issueOAuthGrantForTest(t, s, cfg.Resource, client, "subject-a")
	ownerB := issueOAuthGrantForTest(t, s, cfg.Resource, client, "subject-b")
	listA, err := s.ListGrants(ctx, "subject-a")
	if err != nil {
		t.Fatal(err)
	}
	listB, err := s.ListGrants(ctx, "subject-b")
	if err != nil {
		t.Fatal(err)
	}
	if len(listA) != 1 || listA[0].ID != ownerA.grant.ID || listA[0].ClientLabel != "Chat App" || listA[0].CreatedAt == 0 || listA[0].ExpiresAt == 0 {
		t.Fatalf("unexpected owner A grant list: %+v", listA)
	}
	if len(listB) != 1 || listB[0].ID != ownerB.grant.ID {
		t.Fatalf("unexpected owner B grant list: %+v", listB)
	}
	if err := s.RevokeGrant(ctx, "subject-b", ownerA.grant.ID); err == nil || errs.Normalize(err).Reason != "oauth_grant_unavailable" {
		t.Fatalf("foreign grant should be unavailable: %v", err)
	}
	if _, err := s.ValidateMCPAccessToken(ctx, ownerA.token.AccessToken, cfg.Resource); err != nil {
		t.Fatalf("foreign revoke changed owner A token: %v", err)
	}
	if _, err := s.exchangeRefresh(ctx, persistentTokenRequest{ClientID: client.ID, RefreshToken: ownerA.token.RefreshToken, Resource: cfg.Resource}); err != nil {
		t.Fatalf("foreign revoke changed owner A refresh: %v", err)
	}
	if err := s.RevokeGrant(ctx, "subject-a", ownerA.grant.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeGrant(ctx, "subject-a", ownerA.grant.ID); err != nil {
		t.Fatalf("owner revoke should be idempotent: %v", err)
	}
	if _, err := s.ValidateMCPAccessToken(ctx, ownerA.token.AccessToken, cfg.Resource); err == nil {
		t.Fatal("revoked grant access token remained valid")
	}
	if _, err := s.exchangeRefresh(ctx, persistentTokenRequest{ClientID: client.ID, RefreshToken: ownerA.token.RefreshToken, Resource: cfg.Resource}); err == nil {
		t.Fatal("revoked grant refresh token remained valid")
	}
	listA, err = s.ListGrants(ctx, "subject-a")
	if err != nil {
		t.Fatal(err)
	}
	if len(listA) != 0 {
		t.Fatalf("revoked grant remained listed: %+v", listA)
	}
	if _, err := s.ValidateMCPAccessToken(ctx, ownerB.token.AccessToken, cfg.Resource); err != nil {
		t.Fatalf("owner A revoke changed owner B token: %v", err)
	}
}

type issuedGrantFixture struct {
	grant GrantSummary
	token PersistentTokenResponse
}

func issueOAuthGrantForTest(t *testing.T, s *PersistentServer, resource string, client Client, subject string) issuedGrantFixture {
	t.Helper()
	pkce, err := NewPKCE()
	if err != nil {
		t.Fatal(err)
	}
	request := AuthorizationRequest{ClientID: client.ID, RedirectURI: client.RedirectURIs[0], Resource: resource, Scope: []string{"mcp", "offline_access"}, State: "state-" + subject, CodeChallenge: pkce.Challenge, CodeChallengeMethod: "S256"}
	code, err := s.IssueCode(context.Background(), request, subject, "browser-"+subject)
	if err != nil {
		t.Fatal(err)
	}
	token := postOAuth(t, s, "/oauth/token", url.Values{"grant_type": {"authorization_code"}, "client_id": {client.ID}, "code": {code.Code}, "redirect_uri": {client.RedirectURIs[0]}, "code_verifier": {pkce.Verifier}})
	var grant GrantSummary
	if err := s.store.DB().QueryRow(`SELECT id,client_id,created_at,expires_at FROM p_oauth_grant WHERE subject=?`, subject).Scan(&grant.ID, new(string), &grant.CreatedAt, &grant.ExpiresAt); err != nil {
		t.Fatal(err)
	}
	return issuedGrantFixture{grant: grant, token: token}
}

func postOAuth(t *testing.T, s *PersistentServer, path string, form url.Values) PersistentTokenResponse {
	t.Helper()
	req := httptest.NewRequest("POST", path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rr := httptest.NewRecorder()
	s.HTTPHandler().ServeHTTP(rr, req)
	var result PersistentTokenResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &result); err != nil {
		t.Fatalf("OAuth response is not JSON (HTTP %d): %v", rr.Code, err)
	}
	if rr.Code != 200 {
		t.Fatalf("OAuth request failed (HTTP %d): %s", rr.Code, rr.Body.String())
	}
	return result
}
