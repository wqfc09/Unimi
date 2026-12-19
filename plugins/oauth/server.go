package oauth

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
)

// ServerConfig controls the local authorization-server state machine. It is
// intentionally provider-neutral: real OpenAI/Gemini login is a later adapter.
type ServerConfig struct {
	Issuer                 string
	Resource               string
	DynamicRedirectURISets [][]string
	CodeTTL                time.Duration
	AccessTTL              time.Duration
	RefreshTTL             time.Duration
	Now                    func() time.Time
	Audit                  func(Event)
}

// Client is a pre-registered OAuth client. Redirect URI matching is exact.
type Client struct {
	ID                string
	RedirectURIs      []string
	Scopes            []string
	Label             string
	SecretSHA256      string
	AllowRegistration bool
}

// AuthorizationRequest is the validated subset of an OAuth authorization
// request. The caller must authenticate the user and explicitly approve it
// before calling IssueCode.
type AuthorizationRequest struct {
	ClientID            string
	RedirectURI         string
	Resource            string
	Scope               []string
	State               string
	CodeChallenge       string
	CodeChallengeMethod string
}

// AuthorizationCode is returned once to the redirecting client. The raw code
// is never retained by the server.
type AuthorizationCode struct {
	Code        string
	State       string
	RedirectURI string
	Issuer      string
}

// TokenResponse is the OAuth token response. Refresh tokens are deliberately
// omitted until the persistent Secret/Auth flow is wired.
type TokenResponse struct {
	AccessToken  string   `json:"access_token"`
	RefreshToken string   `json:"refresh_token,omitempty"`
	TokenType    string   `json:"token_type"`
	ExpiresIn    int64    `json:"expires_in"`
	Scope        []string `json:"scope,omitempty"`
}

// TokenInfo is the non-secret identity and scope projection of an access token.
type TokenInfo struct {
	ClientID         string
	Subject          string
	DelegatingClient string
	Resource         string
	Scope            []string
	ExpiresAt        time.Time
}

// Event is an audit-safe lifecycle event. It never carries raw codes or tokens.
type Event struct {
	Action   string
	ClientID string
	Subject  string
	Success  bool
	Reason   string
	At       time.Time
}

type Server struct {
	mu      sync.Mutex
	cfg     ServerConfig
	clients map[string]Client
	codes   map[string]codeRecord
	tokens  map[string]tokenRecord
}

type codeRecord struct {
	request   AuthorizationRequest
	subject   string
	expiresAt time.Time
	used      bool
}

type tokenRecord struct {
	info      TokenInfo
	revokedAt time.Time
}

var pkceVerifierPattern = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)

// NewServer creates an in-memory MVP authorization server. Persistence and
// browser login are intentionally outside this seam and must be added before
// production deployment.
func NewServer(cfg ServerConfig) (*Server, error) {
	if strings.TrimSpace(cfg.Issuer) == "" {
		return nil, errs.New(errs.InvalidInput, "oauth_issuer_required", "OAuth issuer 不能为空")
	}
	u, err := url.Parse(cfg.Issuer)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, errs.New(errs.InvalidInput, "oauth_issuer_invalid", "OAuth issuer 必须是无查询串的 HTTPS 地址")
	}
	if cfg.CodeTTL <= 0 {
		cfg.CodeTTL = time.Minute
	}
	if cfg.AccessTTL <= 0 {
		cfg.AccessTTL = time.Hour
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Server{cfg: cfg, clients: make(map[string]Client), codes: make(map[string]codeRecord), tokens: make(map[string]tokenRecord)}, nil
}

// RegisterClient installs a pre-registered client. Dynamic registration is not
// enabled in this MVP, avoiding an unauthenticated client-creation surface.
func (s *Server) RegisterClient(client Client) error {
	if client.ID == "" || strings.ContainsAny(client.ID, "\r\n") || len(client.RedirectURIs) == 0 {
		return errs.New(errs.InvalidInput, "oauth_client_invalid", "OAuth 客户端需要 ID 和 redirect URI")
	}
	for _, redirect := range client.RedirectURIs {
		u, err := url.Parse(redirect)
		if err != nil || u.Scheme == "" || u.Host == "" || u.Fragment != "" {
			return errs.New(errs.InvalidInput, "oauth_redirect_invalid", "OAuth redirect URI 无效")
		}
	}
	if len(client.Scopes) == 0 {
		return errs.New(errs.InvalidInput, "oauth_scope_required", "OAuth 客户端需要至少一个 scope")
	}
	client.RedirectURIs = slices.Clone(client.RedirectURIs)
	client.Scopes = slices.Clone(client.Scopes)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clients[client.ID] = client
	return nil
}

// Metadata returns RFC 8414-style discovery data without secrets.
func (s *Server) Metadata() map[string]any {
	return map[string]any{
		"issuer":                           s.cfg.Issuer,
		"authorization_endpoint":           strings.TrimRight(s.cfg.Issuer, "/") + "/oauth/authorize",
		"token_endpoint":                   strings.TrimRight(s.cfg.Issuer, "/") + "/oauth/token",
		"response_types_supported":         []string{"code"},
		"grant_types_supported":            []string{"authorization_code"},
		"code_challenge_methods_supported": []string{"S256"},
	}
}

// ValidateAuthorize validates a browser request before showing consent.
func (s *Server) ValidateAuthorize(req AuthorizationRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.validateAuthorizeLocked(req)
}

func (s *Server) validateAuthorizeLocked(req AuthorizationRequest) error {
	client, ok := s.clients[req.ClientID]
	if !ok {
		return oauthErr(errs.InvalidInput, "oauth_client_unknown", "OAuth 客户端不存在", req.ClientID, false)
	}
	if !slices.Contains(client.RedirectURIs, req.RedirectURI) {
		return oauthErr(errs.InvalidInput, "oauth_redirect_mismatch", "OAuth redirect URI 未登记", req.ClientID, false)
	}
	if req.CodeChallengeMethod != "S256" || !pkceVerifierPattern.MatchString(req.CodeChallenge) {
		return oauthErr(errs.InvalidInput, "oauth_pkce_required", "OAuth 必须使用 S256 PKCE", req.ClientID, false)
	}
	if req.State == "" || strings.ContainsAny(req.State, "\r\n") {
		return oauthErr(errs.InvalidInput, "oauth_state_required", "OAuth state 不能为空", req.ClientID, false)
	}
	if len(req.Scope) == 0 {
		return oauthErr(errs.InvalidInput, "oauth_scope_required", "OAuth 必须明确请求 scope", req.ClientID, false)
	}
	for _, scope := range req.Scope {
		if !slices.Contains(client.Scopes, scope) {
			return oauthErr(errs.InvalidInput, "oauth_scope_invalid", "OAuth 请求了客户端未登记的 scope", req.ClientID, false)
		}
	}
	return nil
}

// IssueCode records explicit user consent and issues a one-time authorization
// code. The subject is supplied by the future browser/passkey layer.
func (s *Server) IssueCode(req AuthorizationRequest, subject string) (AuthorizationCode, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.validateAuthorizeLocked(req); err != nil {
		return AuthorizationCode{}, err
	}
	if strings.TrimSpace(subject) == "" {
		return AuthorizationCode{}, oauthErr(errs.PermissionDenied, "oauth_user_required", "需要已认证用户批准授权", req.ClientID, false)
	}
	raw, err := randomOpaque(32)
	if err != nil {
		return AuthorizationCode{}, errs.Wrap(err, errs.Unavailable, "oauth_random_unavailable", "无法生成授权码")
	}
	now := s.cfg.Now().UTC()
	s.codes[hashOpaque(raw)] = codeRecord{request: req, subject: subject, expiresAt: now.Add(s.cfg.CodeTTL)}
	s.audit(Event{Action: "authorize", ClientID: req.ClientID, Subject: subject, Success: true, At: now})
	return AuthorizationCode{Code: raw, State: req.State, RedirectURI: req.RedirectURI}, nil
}

// ExchangeCode atomically consumes a code. A failed verifier also consumes it,
// preventing repeated guesses against a one-time authorization artifact.
func (s *Server) ExchangeCode(code, clientID, redirectURI, verifier string) (TokenResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.cfg.Now().UTC()
	hash := hashOpaque(code)
	record, ok := s.codes[hash]
	if !ok || record.used || !now.Before(record.expiresAt) {
		return TokenResponse{}, oauthErr(errs.PermissionDenied, "oauth_code_invalid", "授权码无效或已过期", clientID, false)
	}
	record.used = true
	s.codes[hash] = record
	if record.request.ClientID != clientID || record.request.RedirectURI != redirectURI || !verifyPKCE(record.request.CodeChallenge, verifier) {
		s.audit(Event{Action: "token_exchange", ClientID: clientID, Success: false, Reason: "oauth_code_binding_invalid", At: now})
		return TokenResponse{}, oauthErr(errs.PermissionDenied, "oauth_code_binding_invalid", "授权码绑定校验失败", clientID, false)
	}
	raw, err := randomOpaque(32)
	if err != nil {
		return TokenResponse{}, errs.Wrap(err, errs.Unavailable, "oauth_random_unavailable", "无法生成访问令牌")
	}
	info := TokenInfo{ClientID: clientID, Subject: record.subject, Scope: slices.Clone(record.request.Scope), ExpiresAt: now.Add(s.cfg.AccessTTL)}
	s.tokens[hashOpaque(raw)] = tokenRecord{info: info}
	s.audit(Event{Action: "token_exchange", ClientID: clientID, Subject: info.Subject, Success: true, At: now})
	return TokenResponse{AccessToken: raw, TokenType: "Bearer", ExpiresIn: int64(s.cfg.AccessTTL / time.Second), Scope: slices.Clone(info.Scope)}, nil
}

// ValidateAccessToken returns the safe identity projection for a live token.
func (s *Server) ValidateAccessToken(token string) (TokenInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	record, ok := s.tokens[hashOpaque(token)]
	if !ok || !record.revokedAt.IsZero() || !s.cfg.Now().UTC().Before(record.info.ExpiresAt) {
		return TokenInfo{}, oauthErr(errs.PermissionDenied, "oauth_token_invalid", "访问令牌无效、已撤销或已过期", "", false)
	}
	return TokenInfo{ClientID: record.info.ClientID, Subject: record.info.Subject, Scope: slices.Clone(record.info.Scope), ExpiresAt: record.info.ExpiresAt}, nil
}

// RevokeToken revokes one access token. The raw token is never logged or stored.
func (s *Server) RevokeToken(token string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	hash := hashOpaque(token)
	record, ok := s.tokens[hash]
	if !ok {
		return oauthErr(errs.NotFound, "oauth_token_not_found", "访问令牌不存在", "", false)
	}
	if record.revokedAt.IsZero() {
		record.revokedAt = s.cfg.Now().UTC()
		s.tokens[hash] = record
		s.audit(Event{Action: "revoke", ClientID: record.info.ClientID, Subject: record.info.Subject, Success: true, At: record.revokedAt})
	}
	return nil
}

func (s *Server) audit(event Event) {
	if s.cfg.Audit != nil {
		s.cfg.Audit(event)
	}
}

func oauthErr(code errs.Code, reason, message, client string, retryable bool) *errs.Error {
	err := errs.New(code, reason, message)
	err.Retryable = retryable
	if client != "" {
		err.With("client_id", client)
	}
	return err
}

func randomOpaque(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func hashOpaque(value string) string {
	sum := sha256.Sum256([]byte(value))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func verifyPKCE(challenge, verifier string) bool {
	if !pkceVerifierPattern.MatchString(verifier) {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:]) == challenge
}

// HTTPHandler exposes the provider-neutral discovery and token lifecycle seam.
// Browser login/consent is deliberately not handled here; the UI must call
// IssueCode only after its own authenticated approval step.
func (s *Server) HTTPHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/.well-known/oauth-authorization-server":
			writeJSON(w, http.StatusOK, s.Metadata())
		case r.Method == http.MethodPost && r.URL.Path == "/oauth/token":
			s.handleToken(w, r)
		case r.Method == http.MethodPost && r.URL.Path == "/oauth/revoke":
			s.handleRevoke(w, r)
		default:
			http.NotFound(w, r)
		}
	})
}

func (s *Server) handleToken(w http.ResponseWriter, r *http.Request) {
	params, err := parseOAuthParams(r, map[string]bool{"grant_type": true, "code": true, "client_id": true, "redirect_uri": true, "code_verifier": true})
	if err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", err)
		return
	}
	if params["grant_type"] != "authorization_code" {
		writeOAuthError(w, http.StatusBadRequest, "unsupported_grant_type", errs.New(errs.InvalidInput, "oauth_grant_type_invalid", "只支持 authorization_code"))
		return
	}
	for _, key := range []string{"code", "client_id", "redirect_uri", "code_verifier"} {
		if params[key] == "" {
			writeOAuthError(w, http.StatusBadRequest, "invalid_request", errs.New(errs.InvalidInput, "oauth_parameter_required", "OAuth token 参数缺失"))
			return
		}
	}
	token, err := s.ExchangeCode(params["code"], params["client_id"], params["redirect_uri"], params["code_verifier"])
	if err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", err)
		return
	}
	writeJSONNoStore(w, http.StatusOK, token)
}

func (s *Server) handleRevoke(w http.ResponseWriter, r *http.Request) {
	params, err := parseOAuthParams(r, map[string]bool{"token": true})
	if err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", err)
		return
	}
	if params["token"] == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", errs.New(errs.InvalidInput, "oauth_token_required", "OAuth revoke 需要 token"))
		return
	}
	if err := s.RevokeToken(params["token"]); err != nil {
		if errs.Normalize(err).Reason != "oauth_token_not_found" {
			writeOAuthError(w, http.StatusBadRequest, "invalid_request", err)
			return
		}
	}
	// RFC 7009 permits an already invalid token to be treated as revoked.
	writeJSONNoStore(w, http.StatusOK, map[string]string{})
}

func parseOAuthParams(r *http.Request, allowed map[string]bool) (map[string]string, error) {
	const maxBody = 64 << 10
	if r.Body == nil {
		return nil, errs.New(errs.InvalidInput, "oauth_body_required", "OAuth 请求需要请求体")
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		return nil, errs.Wrap(err, errs.InvalidInput, "oauth_body_invalid", "OAuth 请求体无法读取")
	}
	if len(body) > maxBody {
		return nil, errs.New(errs.InvalidInput, "oauth_body_too_large", "OAuth 请求体过大")
	}
	params := make(map[string]string)
	contentType := strings.ToLower(strings.Split(r.Header.Get("Content-Type"), ";")[0])
	switch contentType {
	case "application/json":
		parsed, err := parseJSONObjectParams(body, allowed)
		if err != nil {
			return nil, err
		}
		params = parsed
	case "application/x-www-form-urlencoded", "":
		values, err := url.ParseQuery(string(body))
		if err != nil {
			return nil, errs.New(errs.InvalidInput, "oauth_form_invalid", "OAuth 表单请求无效")
		}
		for key, values := range values {
			if !allowed[key] {
				return nil, errs.New(errs.InvalidInput, "oauth_parameter_unknown", "OAuth 请求包含未知参数")
			}
			if len(values) != 1 {
				return nil, errs.New(errs.InvalidInput, "oauth_parameter_duplicate", "OAuth 参数不得重复")
			}
			params[key] = values[0]
		}
	default:
		return nil, errs.New(errs.InvalidInput, "oauth_content_type_invalid", "OAuth 只接受 JSON 或表单请求")
	}
	return params, nil
}

// parseJSONObjectParams deliberately walks object tokens instead of decoding
// into a map, because encoding/json maps silently keep only the last duplicate
// key. OAuth requests must reject duplicate parameters.
func parseJSONObjectParams(body []byte, allowed map[string]bool) (map[string]string, error) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	first, err := decoder.Token()
	if err != nil {
		return nil, errs.New(errs.InvalidInput, "oauth_json_invalid", "OAuth JSON 请求无效")
	}
	delim, ok := first.(json.Delim)
	if !ok || delim != '{' {
		return nil, errs.New(errs.InvalidInput, "oauth_json_invalid", "OAuth JSON 请求必须是对象")
	}
	params := make(map[string]string)
	seen := make(map[string]struct{})
	for decoder.More() {
		keyToken, err := decoder.Token()
		key, ok := keyToken.(string)
		if err != nil || !ok || key == "" {
			return nil, errs.New(errs.InvalidInput, "oauth_json_invalid", "OAuth JSON 字段名无效")
		}
		if _, duplicate := seen[key]; duplicate {
			return nil, errs.New(errs.InvalidInput, "oauth_parameter_duplicate", "OAuth 参数不得重复")
		}
		seen[key] = struct{}{}
		if !allowed[key] {
			return nil, errs.New(errs.InvalidInput, "oauth_parameter_unknown", "OAuth 请求包含未知参数")
		}
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			return nil, errs.New(errs.InvalidInput, "oauth_json_invalid", "OAuth JSON 请求无效")
		}
		var text *string
		if err := json.Unmarshal(raw, &text); err != nil || text == nil {
			return nil, errs.New(errs.InvalidInput, "oauth_parameter_type_invalid", "OAuth 参数必须是字符串")
		}
		params[key] = *text
	}
	last, err := decoder.Token()
	if err != nil {
		return nil, errs.New(errs.InvalidInput, "oauth_json_invalid", "OAuth JSON 请求无效")
	}
	lastDelim, ok := last.(json.Delim)
	if !ok || lastDelim != '}' {
		return nil, errs.New(errs.InvalidInput, "oauth_json_invalid", "OAuth JSON 请求必须是对象")
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return nil, errs.New(errs.InvalidInput, "oauth_json_invalid", "OAuth JSON 请求包含多余内容")
	}
	return params, nil
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeJSONNoStore(w http.ResponseWriter, status int, value any) { writeJSON(w, status, value) }

func writeOAuthError(w http.ResponseWriter, status int, code string, err error) {
	message := errs.Normalize(err).Message
	writeJSON(w, status, map[string]string{"error": code, "error_description": message})
}
