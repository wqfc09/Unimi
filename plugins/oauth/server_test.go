package oauth

import (
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
)

func serverFixture(t *testing.T) (*Server, *time.Time, *[]Event) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	events := []Event{}
	s, err := NewServer(ServerConfig{Issuer: "https://unimi.example.test", CodeTTL: time.Minute, AccessTTL: 5 * time.Minute, Now: func() time.Time { return now }, Audit: func(e Event) { events = append(events, e) }})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterClient(Client{ID: "client", Label: "fixture", RedirectURIs: []string{"https://client.example.test/cb"}, Scopes: []string{"files.read", "files.write"}}); err != nil {
		t.Fatal(err)
	}
	return s, &now, &events
}

func authRequest(t *testing.T) AuthorizationRequest {
	t.Helper()
	p, err := NewPKCE()
	if err != nil {
		t.Fatal(err)
	}
	return AuthorizationRequest{ClientID: "client", RedirectURI: "https://client.example.test/cb", Scope: []string{"files.read"}, State: "state-fixture", CodeChallenge: p.Challenge, CodeChallengeMethod: "S256"}
}

func TestAuthorizationServerPKCEIssueExchangeRevoke(t *testing.T) {
	s, _, events := serverFixture(t)
	p, err := NewPKCE()
	if err != nil {
		t.Fatal(err)
	}
	req := AuthorizationRequest{ClientID: "client", RedirectURI: "https://client.example.test/cb", Scope: []string{"files.read"}, State: "state-fixture", CodeChallenge: p.Challenge, CodeChallengeMethod: "S256"}
	if err := s.ValidateAuthorize(req); err != nil {
		t.Fatal(err)
	}
	issued, err := s.IssueCode(req, "prn_fixture")
	if err != nil {
		t.Fatal(err)
	}
	if issued.Code == "" || issued.State != req.State || issued.RedirectURI != req.RedirectURI {
		t.Fatalf("unexpected code response: %+v", issued)
	}
	tok, err := s.ExchangeCode(issued.Code, req.ClientID, req.RedirectURI, p.Verifier)
	if err != nil {
		t.Fatal(err)
	}
	if tok.AccessToken == "" || tok.TokenType != "Bearer" || tok.ExpiresIn != 300 || len(tok.Scope) != 1 {
		t.Fatalf("unexpected token: %+v", tok)
	}
	info, err := s.ValidateAccessToken(tok.AccessToken)
	if err != nil || info.Subject != "prn_fixture" || info.Scope[0] != "files.read" {
		t.Fatalf("validate token: %+v %v", info, err)
	}
	if err := s.RevokeToken(tok.AccessToken); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ValidateAccessToken(tok.AccessToken); err == nil || errs.Normalize(err).Reason != "oauth_token_invalid" {
		t.Fatalf("revoked token accepted: %v", err)
	}
	if len(*events) != 3 || (*events)[0].Action != "authorize" || (*events)[1].Action != "token_exchange" || (*events)[2].Action != "revoke" {
		t.Fatalf("unexpected audit events: %+v", *events)
	}
	for _, event := range *events {
		if strings.Contains(event.Reason, issued.Code) || strings.Contains(event.Subject, tok.AccessToken) {
			t.Fatal("raw credential leaked into audit")
		}
	}
}

func TestAuthorizationServerRejectsInvalidBindingAndConsumesCode(t *testing.T) {
	s, _, _ := serverFixture(t)
	p, err := NewPKCE()
	if err != nil {
		t.Fatal(err)
	}
	req := authRequest(t)
	req.CodeChallenge = p.Challenge
	code, err := s.IssueCode(req, "prn_fixture")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ExchangeCode(code.Code, req.ClientID, req.RedirectURI, "bad-verifier-that-is-long-enough-but-not-matching-123456789"); err == nil || errs.Normalize(err).Reason != "oauth_code_binding_invalid" {
		t.Fatalf("wrong verifier result: %v", err)
	}
	if _, err := s.ExchangeCode(code.Code, req.ClientID, req.RedirectURI, p.Verifier); err == nil || errs.Normalize(err).Reason != "oauth_code_invalid" {
		t.Fatalf("consumed code accepted: %v", err)
	}
}

func TestAuthorizationServerRejectsUnsupportedRequests(t *testing.T) {
	s, _, _ := serverFixture(t)
	p, err := NewPKCE()
	if err != nil {
		t.Fatal(err)
	}
	base := AuthorizationRequest{ClientID: "client", RedirectURI: "https://client.example.test/cb", Scope: []string{"files.read"}, State: "state", CodeChallenge: p.Challenge, CodeChallengeMethod: "S256"}
	cases := []struct {
		name   string
		mutate func(*AuthorizationRequest)
		reason string
	}{
		{"unknown-client", func(r *AuthorizationRequest) { r.ClientID = "unknown" }, "oauth_client_unknown"},
		{"redirect", func(r *AuthorizationRequest) { r.RedirectURI = "https://evil.example.test/cb" }, "oauth_redirect_mismatch"},
		{"no-pkce", func(r *AuthorizationRequest) { r.CodeChallenge = "" }, "oauth_pkce_required"},
		{"wrong-method", func(r *AuthorizationRequest) { r.CodeChallengeMethod = "plain" }, "oauth_pkce_required"},
		{"no-state", func(r *AuthorizationRequest) { r.State = "" }, "oauth_state_required"},
		{"unknown-scope", func(r *AuthorizationRequest) { r.Scope = []string{"admin"} }, "oauth_scope_invalid"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := base
			tc.mutate(&req)
			err := s.ValidateAuthorize(req)
			if err == nil || errs.Normalize(err).Reason != tc.reason {
				t.Fatalf("expected %s, got %v", tc.reason, err)
			}
		})
	}
	if _, err := s.IssueCode(base, ""); err == nil || errs.Normalize(err).Reason != "oauth_user_required" {
		t.Fatalf("missing authenticated subject accepted: %v", err)
	}
}

func TestAuthorizationServerExpiry(t *testing.T) {
	s, now, _ := serverFixture(t)
	p, err := NewPKCE()
	if err != nil {
		t.Fatal(err)
	}
	req := AuthorizationRequest{ClientID: "client", RedirectURI: "https://client.example.test/cb", Scope: []string{"files.read"}, State: "state", CodeChallenge: p.Challenge, CodeChallengeMethod: "S256"}
	code, err := s.IssueCode(req, "prn_fixture")
	if err != nil {
		t.Fatal(err)
	}
	*now = (*now).Add(2 * time.Minute)
	if _, err := s.ExchangeCode(code.Code, req.ClientID, req.RedirectURI, p.Verifier); err == nil || errs.Normalize(err).Reason != "oauth_code_invalid" {
		t.Fatalf("expired code accepted: %v", err)
	}
}

func TestAuthorizationServerHTTPMetadataAndTokenForm(t *testing.T) {
	s, _, _ := serverFixture(t)
	h := s.HTTPHandler()
	req := httptest.NewRequest("GET", "/.well-known/oauth-authorization-server", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "authorization_endpoint") || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("metadata response: %d %s", rec.Code, rec.Body.String())
	}

	p, err := NewPKCE()
	if err != nil {
		t.Fatal(err)
	}
	authReq := AuthorizationRequest{ClientID: "client", RedirectURI: "https://client.example.test/cb", Scope: []string{"files.read"}, State: "state", CodeChallenge: p.Challenge, CodeChallengeMethod: "S256"}
	code, err := s.IssueCode(authReq, "prn_fixture")
	if err != nil {
		t.Fatal(err)
	}
	form := url.Values{"grant_type": {"authorization_code"}, "code": {code.Code}, "client_id": {"client"}, "redirect_uri": {authReq.RedirectURI}, "code_verifier": {p.Verifier}}
	req = httptest.NewRequest("POST", "/oauth/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "access_token") {
		t.Fatalf("token response: %d %s", rec.Code, rec.Body.String())
	}
}

func TestAuthorizationServerHTTPRejectsUnknownAndDuplicateParameters(t *testing.T) {
	s, _, _ := serverFixture(t)
	h := s.HTTPHandler()
	for _, body := range []string{"grant_type=authorization_code&unknown=x", "grant_type=authorization_code&grant_type=authorization_code"} {
		req := httptest.NewRequest("POST", "/oauth/token", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 400 || !strings.Contains(rec.Body.String(), `"error":"invalid_request"`) {
			t.Fatalf("invalid request accepted: %d %s", rec.Code, rec.Body.String())
		}
	}
	for _, body := range []string{`{"grant_type":"authorization_code","unknown":"x"}`, `{"grant_type":1}`, `{"grant_type":"authorization_code","grant_type":"authorization_code"}`} {
		req := httptest.NewRequest("POST", "/oauth/token", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 400 {
			t.Fatalf("invalid JSON accepted: %d %s", rec.Code, rec.Body.String())
		}
	}
}

func TestAuthorizationServerHTTPRevokeIsIdempotent(t *testing.T) {
	s, _, _ := serverFixture(t)
	h := s.HTTPHandler()
	req := httptest.NewRequest("POST", "/oauth/revoke", strings.NewReader("token=unknown"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("unknown token revoke was not idempotent: %d %s", rec.Code, rec.Body.String())
	}
}
