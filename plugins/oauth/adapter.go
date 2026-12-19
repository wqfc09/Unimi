// Package oauth contains provider adapters. It is deliberately outside Core:
// endpoint formats and OAuth HTTP details belong to a plugin.
package oauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type Config struct {
	Issuer                 string
	ClientID               string
	Scopes                 []string
	Audience               string
	AuthorizationURL       string
	TokenURL               string
	DeviceAuthorizationURL string
	RedirectURL            string
}

type PKCE struct{ Verifier, Challenge, State string }

func NewPKCE() (PKCE, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return PKCE{}, err
	}
	verifier := base64.RawURLEncoding.EncodeToString(buf)
	h := sha256.Sum256([]byte(verifier))
	return PKCE{Verifier: verifier, Challenge: base64.RawURLEncoding.EncodeToString(h[:]), State: verifier[:16]}, nil
}

func (c Config) AuthorizationURLFor(p PKCE) (string, error) {
	if c.AuthorizationURL == "" || c.ClientID == "" || c.RedirectURL == "" || p.Challenge == "" || p.State == "" {
		return "", fmt.Errorf("oauth authorization config incomplete")
	}
	u, err := url.Parse(c.AuthorizationURL)
	if err != nil {
		return "", err
	}
	q := u.Query()
	q.Set("client_id", c.ClientID)
	q.Set("redirect_uri", c.RedirectURL)
	q.Set("response_type", "code")
	q.Set("code_challenge", p.Challenge)
	q.Set("code_challenge_method", "S256")
	q.Set("state", p.State)
	q.Set("scope", strings.Join(c.Scopes, " "))
	if c.Audience != "" {
		q.Set("audience", c.Audience)
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

type Token struct {
	AccessToken  string
	RefreshToken string
	ExpiresAt    time.Time
	TokenType    string
	Scope        string
}

// TokenState is the provider-neutral lifecycle state exposed to callers. The
// token value itself must stay in runtime memory and is never part of this
// projection.
type TokenState string

const (
	TokenFresh           TokenState = "fresh"
	TokenRefreshRequired TokenState = "refresh_required"
	TokenExpired         TokenState = "expired"
	TokenInvalid         TokenState = "invalid"
)

// Validate checks the in-memory token at the provider boundary. It does not
// call a provider and does not persist either token value.
func (t Token) Validate(now time.Time) error {
	if strings.TrimSpace(t.AccessToken) == "" || strings.ContainsAny(t.AccessToken, "\r\n") {
		return fmt.Errorf("oauth access token is missing or invalid")
	}
	if now.IsZero() || t.ExpiresAt.IsZero() {
		return fmt.Errorf("oauth access expiry is missing")
	}
	if !t.ExpiresAt.After(now) {
		return fmt.Errorf("oauth access token is expired")
	}
	if t.TokenType != "" && strings.ContainsAny(t.TokenType, "\r\n") {
		return fmt.Errorf("oauth token type is invalid")
	}
	if strings.ContainsAny(t.RefreshToken, "\r\n") {
		return fmt.Errorf("oauth refresh token is invalid")
	}
	return nil
}

// State returns a cheap local lifecycle decision. A skew reserves time for
// request setup and transport; callers should refresh before crossing it.
func (t Token) State(now time.Time, skew time.Duration) TokenState {
	if strings.TrimSpace(t.AccessToken) == "" || now.IsZero() || t.ExpiresAt.IsZero() {
		return TokenInvalid
	}
	if !t.ExpiresAt.After(now) {
		return TokenExpired
	}
	if skew < 0 {
		skew = 0
	}
	if !t.ExpiresAt.After(now.Add(skew)) {
		return TokenRefreshRequired
	}
	return TokenFresh
}

// Fresh reports whether the token can be used for a request with the given
// safety skew.
func (t Token) Fresh(now time.Time, skew time.Duration) bool {
	return t.State(now, skew) == TokenFresh
}

// AuthorizationHeader projects a valid runtime token into a temporary header.
// It deliberately rejects expired or refresh-required tokens instead of
// silently sending a token that may fail halfway through a request.
func (t Token) AuthorizationHeader(now time.Time, skew time.Duration) (string, error) {
	if !t.Fresh(now, skew) {
		return "", fmt.Errorf("oauth access token is not fresh: %s", t.State(now, skew))
	}
	typ := t.TokenType
	if typ == "" {
		typ = "Bearer"
	}
	return typ + " " + t.AccessToken, nil
}

type DeviceAuthorization struct {
	DeviceCode              string
	UserCode                string
	VerificationURI         string
	VerificationURIComplete string
	ExpiresIn               int64
	Interval                int64
}

type Adapter struct {
	Config Config
	Client *http.Client
}

// BeginDevice starts an OAuth device flow. Polling and user interaction stay
// outside this adapter so the caller can apply its own cancellation policy.
func (a Adapter) BeginDevice(ctx context.Context) (DeviceAuthorization, error) {
	if a.Config.DeviceAuthorizationURL == "" || a.Config.ClientID == "" {
		return DeviceAuthorization{}, fmt.Errorf("oauth device endpoint unavailable")
	}
	form := url.Values{"client_id": {a.Config.ClientID}, "scope": {strings.Join(a.Config.Scopes, " ")}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.Config.DeviceAuthorizationURL, strings.NewReader(form.Encode()))
	if err != nil {
		return DeviceAuthorization{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	client := a.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return DeviceAuthorization{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return DeviceAuthorization{}, fmt.Errorf("oauth device exchange status %s", resp.Status)
	}
	var body struct {
		DeviceCode              string `json:"device_code"`
		UserCode                string `json:"user_code"`
		VerificationURI         string `json:"verification_uri"`
		VerificationURIComplete string `json:"verification_uri_complete"`
		ExpiresIn               int64  `json:"expires_in"`
		Interval                int64  `json:"interval"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return DeviceAuthorization{}, err
	}
	if body.DeviceCode == "" || body.ExpiresIn <= 0 {
		return DeviceAuthorization{}, fmt.Errorf("oauth device response incomplete")
	}
	return DeviceAuthorization{DeviceCode: body.DeviceCode, UserCode: body.UserCode, VerificationURI: body.VerificationURI, VerificationURIComplete: body.VerificationURIComplete, ExpiresIn: body.ExpiresIn, Interval: body.Interval}, nil
}

func (a Adapter) ExchangeCode(ctx context.Context, code string, p PKCE) (Token, error) {
	return a.exchange(ctx, url.Values{"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {p.Verifier}, "client_id": {a.Config.ClientID}, "redirect_uri": {a.Config.RedirectURL}})
}

func (a Adapter) ExchangeRefresh(ctx context.Context, refresh string) (Token, error) {
	token, err := a.exchange(ctx, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {a.Config.ClientID}, "scope": {strings.Join(a.Config.Scopes, " ")}})
	if err != nil {
		return Token{}, err
	}
	// Providers are allowed to omit refresh_token on rotation. Keep the
	// caller's existing runtime-only value until a replacement is returned.
	if token.RefreshToken == "" {
		token.RefreshToken = refresh
	}
	return token, nil
}

func (a Adapter) exchange(ctx context.Context, form url.Values) (Token, error) {
	if a.Config.TokenURL == "" {
		return Token{}, fmt.Errorf("oauth token endpoint unavailable")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.Config.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return Token{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	client := a.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return Token{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return Token{}, fmt.Errorf("oauth token exchange status %s", resp.Status)
	}
	var body struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
		TokenType    string `json:"token_type"`
		Scope        string `json:"scope"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return Token{}, err
	}
	if body.AccessToken == "" || body.ExpiresIn <= 0 {
		return Token{}, fmt.Errorf("oauth token response incomplete")
	}
	return Token{AccessToken: body.AccessToken, RefreshToken: body.RefreshToken, ExpiresAt: time.Now().Add(time.Duration(body.ExpiresIn) * time.Second), TokenType: body.TokenType, Scope: body.Scope}, nil
}
