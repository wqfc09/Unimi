package oauth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestTokenLifecycleAndAuthorizationProjection(t *testing.T) {
	now := time.Unix(1000, 0)
	token := Token{AccessToken: "access", RefreshToken: "refresh", ExpiresAt: now.Add(time.Minute), TokenType: "Bearer"}
	if token.State(now, 10*time.Second) != TokenFresh || !token.Fresh(now, 10*time.Second) {
		t.Fatalf("fresh token state=%s", token.State(now, 10*time.Second))
	}
	header, err := token.AuthorizationHeader(now, 10*time.Second)
	if err != nil || header != "Bearer access" {
		t.Fatalf("header=%q err=%v", header, err)
	}
	if token.State(now, time.Minute) != TokenRefreshRequired {
		t.Fatalf("expected refresh-required, got %s", token.State(now, time.Minute))
	}
	expired := token
	expired.ExpiresAt = now
	if expired.State(now, 0) != TokenExpired || expired.Fresh(now, 0) {
		t.Fatalf("expired token accepted")
	}
	if _, err := expired.AuthorizationHeader(now, 0); err == nil {
		t.Fatalf("expired token projected")
	}
	if err := (Token{AccessToken: "access", ExpiresAt: now.Add(time.Minute)}).Validate(now); err != nil {
		t.Fatalf("default token type should validate: %v", err)
	}
	if err := (Token{AccessToken: "access\n", ExpiresAt: now.Add(time.Minute)}).Validate(now); err == nil {
		t.Fatalf("token newline accepted")
	}
}

func TestPKCEAndFixtureExchange(t *testing.T) {
	p, err := NewPKCE()
	if err != nil {
		t.Fatal(err)
	}
	if p.Verifier == "" || p.Challenge == "" || p.State == "" {
		t.Fatal("pkce fields missing")
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.FormValue("grant_type") != "authorization_code" || r.FormValue("code_verifier") != p.Verifier {
			t.Fatalf("unexpected request: %s %s", r.Method, r.FormValue("grant_type"))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "fixture-access", "expires_in": 60, "token_type": "Bearer"})
	}))
	defer ts.Close()
	a := Adapter{Config: Config{ClientID: "client", TokenURL: ts.URL, RedirectURL: "http://localhost/cb"}, Client: ts.Client()}
	tok, err := a.ExchangeCode(context.Background(), "fixture-code", p)
	if err != nil || tok.AccessToken != "fixture-access" {
		t.Fatalf("exchange: %+v %v", tok, err)
	}
}

func TestAuthorizationURLIsConfiguredAndProviderNeutral(t *testing.T) {
	p, _ := NewPKCE()
	a, err := (Config{ClientID: "client", AuthorizationURL: "https://issuer.example/authorize", RedirectURL: "http://localhost/cb", Scopes: []string{"files.read"}}).AuthorizationURLFor(p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(a, "code_challenge_method=S256") || !strings.Contains(a, "scope=files.read") {
		t.Fatalf("unexpected authorization URL: %s", a)
	}
}

func TestDeviceAuthorizationFixture(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("client_id") != "client" {
			t.Fatalf("missing client id")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"device_code": "device", "user_code": "ABCD", "verification_uri": "https://issuer/device", "expires_in": 300, "interval": 5})
	}))
	defer ts.Close()
	a := Adapter{Config: Config{ClientID: "client", DeviceAuthorizationURL: ts.URL, Scopes: []string{"files.read"}}, Client: ts.Client()}
	d, err := a.BeginDevice(context.Background())
	if err != nil || d.DeviceCode != "device" || d.ExpiresIn != 300 {
		t.Fatalf("device flow: %+v %v", d, err)
	}
}
