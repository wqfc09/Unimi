package oauth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
)

//go:embed migrations/*.sql
var lifecycleMigrations embed.FS

// PersistentServer stores OAuth credentials as digests in plugin-owned tables.
// App composition supplies the authenticated principal and existing Authz client.
type PersistentServer struct {
	mu        sync.RWMutex
	cfg       ServerConfig
	store     host.Store
	clients   map[string]Client
	templates map[string]Client
	pending   map[string]pendingRegistration
}

// PersistentTokenResponse uses the OAuth wire format. The legacy Server keeps
// its existing in-memory TokenResponse behavior for compatibility tests.
type PersistentTokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token,omitempty"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	Scope        string `json:"scope"`
}

type persistentTokenRequest struct {
	GrantType    string `json:"grant_type"`
	Code         string `json:"code"`
	RefreshToken string `json:"refresh_token"`
	ClientID     string `json:"client_id"`
	RedirectURI  string `json:"redirect_uri"`
	Verifier     string `json:"code_verifier"`
	Resource     string `json:"resource"`
}

type dynamicRegistrationRequest struct {
	RedirectURIs            []string `json:"redirect_uris"`
	ClientName              string   `json:"client_name,omitempty"`
	GrantTypes              []string `json:"grant_types,omitempty"`
	ResponseTypes           []string `json:"response_types,omitempty"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method,omitempty"`
	Scope                   string   `json:"scope,omitempty"`
}

type persistentClientAuth struct {
	clientID string
	secret   string
	method   string
}

// NewPersistentServer migrates plugin-owned tables and synchronizes current
// static clients. Dynamic clients survive restarts while their admission
// template remains configured.
func NewPersistentServer(ctx context.Context, storage host.Store, cfg ServerConfig, clients []Client) (*PersistentServer, error) {
	if storage == nil {
		return nil, errs.New(errs.InvalidInput, "oauth_store_required", "持久 OAuth 服务需要宿主 Store")
	}
	if err := validatePersistentConfig(&cfg); err != nil {
		return nil, err
	}
	configured := make(map[string]Client, len(clients))
	for _, client := range clients {
		for _, set := range cfg.DynamicRedirectURISets {
			normalizedSet := slices.Clone(set)
			sort.Strings(normalizedSet)
			if slices.Equal(client.RedirectURIs, normalizedSet) {
				client.AllowRegistration = true
			}
		}
		normalized, err := normalizePersistentClient(client)
		if err != nil {
			return nil, err
		}
		if _, exists := configured[normalized.ID]; exists {
			return nil, errs.New(errs.Conflict, "oauth_client_duplicate", "OAuth 客户端 ID 重复")
		}
		configured[normalized.ID] = normalized
	}
	if err := migratePersistentOAuth(ctx, storage); err != nil {
		return nil, err
	}
	s := &PersistentServer{cfg: cfg, store: storage, clients: map[string]Client{}, templates: configured, pending: make(map[string]pendingRegistration)}
	if err := s.syncClients(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

func validatePersistentConfig(cfg *ServerConfig) error {
	issuer, err := url.Parse(cfg.Issuer)
	if err != nil || issuer == nil || !validOAuthOrigin(issuer) {
		return errs.New(errs.InvalidInput, "oauth_issuer_invalid", "OAuth issuer 必须是 HTTPS 或回环 HTTP 地址")
	}
	resource, err := url.Parse(cfg.Resource)
	if err != nil || resource == nil || !validOAuthOrigin(resource) {
		return errs.New(errs.InvalidInput, "oauth_resource_invalid", "MCP resource 必须是 HTTPS 或回环 HTTP 地址")
	}
	if cfg.CodeTTL <= 0 {
		cfg.CodeTTL = time.Minute
	}
	if cfg.AccessTTL <= 0 {
		cfg.AccessTTL = time.Hour
	}
	if cfg.RefreshTTL <= 0 {
		cfg.RefreshTTL = 30 * 24 * time.Hour
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return nil
}

func validOAuthOrigin(u *url.URL) bool {
	if u == nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	if u.Scheme != "http" {
		return false
	}
	host := u.Hostname()
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func normalizePersistentClient(client Client) (Client, error) {
	if !validOpaqueIdentifier(client.ID) || strings.ContainsAny(client.Label, "\r\n") {
		return Client{}, errs.New(errs.InvalidInput, "oauth_client_invalid", "OAuth 客户端 ID 或名称无效")
	}
	if client.Label == "" {
		client.Label = client.ID
	}
	if len(client.RedirectURIs) == 0 && !reviewGemini(client) {
		return Client{}, errs.New(errs.InvalidInput, "oauth_client_invalid", "OAuth 客户端需要 redirect URI")
	}
	client.RedirectURIs = slices.Clone(client.RedirectURIs)
	for _, redirect := range client.RedirectURIs {
		u, err := url.Parse(redirect)
		if err != nil || u == nil || u.Scheme == "" || u.Host == "" || u.User != nil || u.Fragment != "" {
			return Client{}, errs.New(errs.InvalidInput, "oauth_redirect_invalid", "OAuth redirect URI 无效")
		}
	}
	sort.Strings(client.RedirectURIs)
	for i := 1; i < len(client.RedirectURIs); i++ {
		if client.RedirectURIs[i] == client.RedirectURIs[i-1] {
			return Client{}, errs.New(errs.InvalidInput, "oauth_redirect_duplicate", "OAuth redirect URI 不得重复")
		}
	}
	if client.SecretSHA256 != "" {
		hash, err := hex.DecodeString(client.SecretSHA256)
		if err != nil || len(hash) != sha256.Size {
			return Client{}, errs.New(errs.InvalidInput, "oauth_client_secret_hash_invalid", "OAuth 客户端 secret_sha256 必须是 SHA-256")
		}
		client.SecretSHA256 = strings.ToLower(client.SecretSHA256)
	}
	if len(client.Scopes) == 0 {
		client.Scopes = []string{"mcp", "offline_access"}
	}
	client.Scopes = persistentScopes(client.Scopes)
	for _, scope := range client.Scopes {
		if scope != "mcp" && scope != "offline_access" {
			return Client{}, errs.New(errs.InvalidInput, "oauth_scope_invalid", "OAuth scope 只支持 mcp 和 offline_access")
		}
	}
	if !slices.Contains(client.Scopes, "mcp") {
		return Client{}, errs.New(errs.InvalidInput, "oauth_scope_required", "OAuth 客户端必须允许 mcp scope")
	}
	return client, nil
}

func persistentScopes(scopes []string) []string {
	result := slices.Clone(scopes)
	sort.Strings(result)
	return slices.Compact(result)
}

func migratePersistentOAuth(ctx context.Context, storage host.Store) error {
	return storage.Tx(ctx, func(tx host.Tx) error {
		if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS p_oauth_schema_version(version INTEGER PRIMARY KEY CHECK(version>0)) STRICT`); err != nil {
			return persistentStorageError(err)
		}
		var version int
		if err := tx.QueryRowContext(ctx, `SELECT coalesce(max(version),0) FROM p_oauth_schema_version`).Scan(&version); err != nil {
			return persistentStorageError(err)
		}
		if version > 1 {
			return errs.New(errs.Precondition, "oauth_schema_too_new", "OAuth 插件数据版本高于当前插件")
		}
		if version == 1 {
			return nil
		}
		schema, err := lifecycleMigrations.ReadFile("migrations/0001_oauth_lifecycle.sql")
		if err != nil {
			return persistentStorageError(err)
		}
		if _, err := tx.ExecContext(ctx, string(schema)); err != nil {
			return persistentStorageError(err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO p_oauth_schema_version(version) VALUES(1)`); err != nil {
			return persistentStorageError(err)
		}
		return nil
	})
}

// DisablePersistentClients revokes all persisted OAuth clients and grants when
// the host starts without any configured chat clients. A fresh install has no
// plugin tables yet, so that case remains a no-op.
func DisablePersistentClients(ctx context.Context, storage host.Store) error {
	if storage == nil {
		return errs.New(errs.InvalidInput, "oauth_store_required", "持久 OAuth 服务需要宿主 Store")
	}
	return storage.Tx(ctx, func(tx host.Tx) error {
		var exists int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name='p_oauth_client'`).Scan(&exists); err != nil {
			return persistentStorageError(err)
		}
		if exists == 0 {
			return nil
		}
		now := time.Now().Unix()
		if _, err := tx.ExecContext(ctx, `UPDATE p_oauth_client SET active=0,updated_at=?`, now); err != nil {
			return persistentStorageError(err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE p_oauth_grant SET revoked_at=coalesce(revoked_at,?)`, now); err != nil {
			return persistentStorageError(err)
		}
		return nil
	})
}

func persistentStorageError(err error) error {
	return errs.Wrap(err, errs.Internal, "oauth_persistence_failed", "OAuth 持久化操作失败")
}

func registrationFingerprint(client Client) string {
	data, _ := json.Marshal(struct {
		ID             string
		RedirectURIs   []string
		Scopes         []string
		SecretRequired bool
	}{client.ID, client.RedirectURIs, client.Scopes, client.SecretSHA256 != ""})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func equalPersistentClient(a, b Client) bool {
	return a.ID == b.ID && a.Label == b.Label && a.SecretSHA256 == b.SecretSHA256 && a.AllowRegistration == b.AllowRegistration && slices.Equal(a.RedirectURIs, b.RedirectURIs) && slices.Equal(a.Scopes, b.Scopes)
}

func redirectSubset(allowed, requested []string) bool {
	if len(requested) == 0 {
		return false
	}
	set := make(map[string]bool, len(allowed))
	for _, value := range allowed {
		set[value] = true
	}
	seen := map[string]bool{}
	for _, value := range requested {
		if !set[value] || seen[value] {
			return false
		}
		seen[value] = true
	}
	return true
}

func (s *PersistentServer) syncClients(ctx context.Context) error {
	activeClients := map[string]Client{}
	err := s.store.Tx(ctx, func(tx host.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT id,label,coalesce(secret_sha256,''),redirect_uris,scopes,allow_registration,is_dynamic,coalesce(template_client,''),coalesce(template_fingerprint,''),active FROM p_oauth_client`)
		if err != nil {
			return persistentStorageError(err)
		}
		type stored struct {
			client                Client
			dynamic               bool
			template, fingerprint string
			active                bool
		}
		known := map[string]stored{}
		for rows.Next() {
			var v stored
			var redirects, scopes string
			var allow, dynamic, active int
			if err := rows.Scan(&v.client.ID, &v.client.Label, &v.client.SecretSHA256, &redirects, &scopes, &allow, &dynamic, &v.template, &v.fingerprint, &active); err != nil {
				rows.Close()
				return persistentStorageError(err)
			}
			if err := json.Unmarshal([]byte(redirects), &v.client.RedirectURIs); err != nil {
				rows.Close()
				return persistentStorageError(err)
			}
			if err := json.Unmarshal([]byte(scopes), &v.client.Scopes); err != nil {
				rows.Close()
				return persistentStorageError(err)
			}
			v.client.AllowRegistration = allow != 0
			v.dynamic = dynamic != 0
			v.active = active != 0
			known[v.client.ID] = v
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return persistentStorageError(err)
		}
		rows.Close()
		for id, old := range known {
			if old.dynamic {
				continue
			}
			current, exists := s.templates[id]
			if !exists || !equalPersistentClient(old.client, current) {
				if _, err := tx.ExecContext(ctx, `UPDATE p_oauth_client SET active=0 WHERE id=?`, id); err != nil {
					return persistentStorageError(err)
				}
				if _, err := tx.ExecContext(ctx, `UPDATE p_oauth_grant SET revoked_at=coalesce(revoked_at,?) WHERE client_id=?`, s.cfg.Now().Unix(), id); err != nil {
					return persistentStorageError(err)
				}
			}
		}
		for _, client := range s.templates {
			redirects, _ := json.Marshal(client.RedirectURIs)
			scopes, _ := json.Marshal(client.Scopes)
			allow := 0
			if client.AllowRegistration {
				allow = 1
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO p_oauth_client(id,label,secret_sha256,redirect_uris,scopes,allow_registration,is_dynamic,active,updated_at) VALUES(?,?,?,?,?,?,0,1,?) ON CONFLICT(id) DO UPDATE SET label=excluded.label,secret_sha256=excluded.secret_sha256,redirect_uris=excluded.redirect_uris,scopes=excluded.scopes,allow_registration=excluded.allow_registration,active=1,updated_at=excluded.updated_at`, client.ID, client.Label, nullable(client.SecretSHA256), string(redirects), string(scopes), allow, s.cfg.Now().Unix()); err != nil {
				return persistentStorageError(err)
			}
			activeClients[client.ID] = client
		}
		for id, old := range known {
			if !old.dynamic || !old.active {
				continue
			}
			template, ok := s.templates[old.template]
			if !ok || !template.AllowRegistration || registrationFingerprint(template) != old.fingerprint || !matchesRegistration(template, old.client.RedirectURIs) || (template.SecretSHA256 != "" && old.client.SecretSHA256 == "") {
				if _, err := tx.ExecContext(ctx, `UPDATE p_oauth_client SET active=0 WHERE id=?`, id); err != nil {
					return persistentStorageError(err)
				}
				if _, err := tx.ExecContext(ctx, `UPDATE p_oauth_grant SET revoked_at=coalesce(revoked_at,?) WHERE client_id=?`, s.cfg.Now().Unix(), id); err != nil {
					return persistentStorageError(err)
				}
				continue
			}
			activeClients[id] = old.client
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.clients = activeClients
	s.mu.Unlock()
	return nil
}

func nullable(v string) any {
	if v == "" {
		return nil
	}
	return v
}

func (s *PersistentServer) ValidateAuthorize(req AuthorizationRequest) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	client, ok := s.clients[req.ClientID]
	if !ok {
		return oauthErr(errs.InvalidInput, "oauth_client_unknown", "OAuth 客户端不存在", req.ClientID, false)
	}
	return s.validateClientRequest(client, req)
}

func (s *PersistentServer) validateClientRequest(client Client, req AuthorizationRequest) error {
	if !slices.Contains(client.RedirectURIs, req.RedirectURI) {
		return oauthErr(errs.InvalidInput, "oauth_redirect_mismatch", "OAuth redirect URI 未登记", req.ClientID, false)
	}
	if req.CodeChallengeMethod != "S256" || !pkceVerifierPattern.MatchString(req.CodeChallenge) {
		return oauthErr(errs.InvalidInput, "oauth_pkce_required", "OAuth 必须使用 S256 PKCE", req.ClientID, false)
	}
	if req.State == "" || strings.ContainsAny(req.State, "\r\n") {
		return oauthErr(errs.InvalidInput, "oauth_state_required", "OAuth state 不能为空", req.ClientID, false)
	}
	if req.Resource != "" && req.Resource != s.cfg.Resource {
		return oauthErr(errs.InvalidInput, "oauth_resource_mismatch", "OAuth resource 不匹配", req.ClientID, false)
	}
	if len(req.Scope) == 0 {
		req.Scope = []string{"mcp"}
	}
	for _, scope := range req.Scope {
		if !slices.Contains(client.Scopes, scope) {
			return oauthErr(errs.InvalidInput, "oauth_scope_invalid", "OAuth scope 未登记", req.ClientID, false)
		}
	}
	return nil
}

func (s *PersistentServer) IssueCode(ctx context.Context, req AuthorizationRequest, principal, delegatingClient string) (AuthorizationCode, error) {
	if err := s.ValidateAuthorize(req); err != nil {
		return AuthorizationCode{}, err
	}
	if strings.TrimSpace(principal) == "" || strings.TrimSpace(delegatingClient) == "" {
		return AuthorizationCode{}, errs.New(errs.PermissionDenied, "oauth_user_required", "授权需要有效用户身份")
	}
	if len(req.Scope) == 0 {
		req.Scope = []string{"mcp"}
	}
	req.Resource = s.cfg.Resource
	code, err := randomOpaque(32)
	if err != nil {
		return AuthorizationCode{}, errs.Wrap(err, errs.Unavailable, "oauth_random_unavailable", "无法生成授权码")
	}
	grant, err := randomOpaque(24)
	if err != nil {
		return AuthorizationCode{}, errs.Wrap(err, errs.Unavailable, "oauth_random_unavailable", "无法生成授权记录")
	}
	scopes, _ := json.Marshal(persistentScopes(req.Scope))
	now := s.cfg.Now()
	codeHash := hashOpaque(code)
	err = s.store.Tx(ctx, func(tx host.Tx) error {
		if _, e := tx.ExecContext(ctx, `INSERT INTO p_oauth_grant(id,client_id,subject,delegating_client,resource,scopes,created_at,expires_at) VALUES(?,?,?,?,?,?,?,?)`, grant, req.ClientID, principal, delegatingClient, s.cfg.Resource, string(scopes), now.Unix(), now.Add(s.cfg.RefreshTTL).Unix()); e != nil {
			return persistentStorageError(e)
		}
		_, e := tx.ExecContext(ctx, `INSERT INTO p_oauth_code(code_hash,grant_id,redirect_uri,code_challenge,expires_at) VALUES(?,?,?,?,?)`, codeHash, grant, req.RedirectURI, req.CodeChallenge, now.Add(s.cfg.CodeTTL).Unix())
		if e != nil {
			return persistentStorageError(e)
		}
		return nil
	})
	if err != nil {
		return AuthorizationCode{}, err
	}
	return AuthorizationCode{Code: code, State: req.State, RedirectURI: req.RedirectURI, Issuer: s.cfg.Issuer}, nil
}

func (s *PersistentServer) ValidateMCPAccessToken(ctx context.Context, raw, resource string) (TokenInfo, error) {
	if resource == "" {
		resource = s.cfg.Resource
	}
	if resource != s.cfg.Resource {
		return TokenInfo{}, errs.New(errs.PermissionDenied, "oauth_resource_mismatch", "访问令牌资源不匹配")
	}
	var info TokenInfo
	var scopes string
	var expires int64
	var accessRevoked, grantRevoked sql.NullInt64
	var active int
	var grantExpires int64
	err := s.store.DB().QueryRowContext(ctx, `SELECT c.id,g.subject,g.delegating_client,g.resource,g.scopes,a.expires_at,a.revoked_at,g.revoked_at,c.active,g.expires_at FROM p_oauth_access a JOIN p_oauth_grant g ON g.id=a.grant_id JOIN p_oauth_client c ON c.id=g.client_id WHERE a.token_hash=?`, hashOpaque(raw)).Scan(&info.ClientID, &info.Subject, &info.DelegatingClient, &info.Resource, &scopes, &expires, &accessRevoked, &grantRevoked, &active, &grantExpires)
	if err != nil {
		if err != sql.ErrNoRows {
			return TokenInfo{}, persistentStorageError(err)
		}
		return TokenInfo{}, errs.New(errs.PermissionDenied, "oauth_token_invalid", "访问令牌无效或已撤销")
	}
	if accessRevoked.Valid || grantRevoked.Valid || active == 0 || json.Unmarshal([]byte(scopes), &info.Scope) != nil || info.Resource != resource || !slices.Contains(info.Scope, "mcp") || expires <= s.cfg.Now().Unix() || grantExpires <= s.cfg.Now().Unix() {
		return TokenInfo{}, errs.New(errs.PermissionDenied, "oauth_token_invalid", "访问令牌无效或已过期")
	}
	info.ExpiresAt = time.Unix(expires, 0)
	return info, nil
}

func (s *PersistentServer) HTTPHandler() http.Handler { return http.HandlerFunc(s.serveOAuth) }

func (s *PersistentServer) serveOAuth(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && r.URL.Path == "/.well-known/oauth-authorization-server" {
		metadata := map[string]any{"issuer": s.cfg.Issuer, "authorization_endpoint": strings.TrimRight(s.cfg.Issuer, "/") + "/oauth/authorize", "token_endpoint": strings.TrimRight(s.cfg.Issuer, "/") + "/oauth/token", "revocation_endpoint": strings.TrimRight(s.cfg.Issuer, "/") + "/oauth/revoke", "response_types_supported": []string{"code"}, "grant_types_supported": []string{"authorization_code", "refresh_token"}, "code_challenge_methods_supported": []string{"S256"}, "token_endpoint_auth_methods_supported": []string{"none", "client_secret_basic", "client_secret_post"}, "scopes_supported": []string{"mcp", "offline_access"}, "authorization_response_iss_parameter_supported": true}
		for _, client := range s.templates {
			if client.AllowRegistration {
				metadata["registration_endpoint"] = strings.TrimRight(s.cfg.Issuer, "/") + "/oauth/register"
				break
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(metadata)
		return
	}
	if r.URL.Path == "/oauth/register" {
		s.registerDynamic(w, r)
		return
	}
	if r.URL.Path == "/oauth/token" {
		s.exchangeToken(w, r)
		return
	}
	if r.URL.Path == "/oauth/revoke" {
		s.revokeToken(w, r)
		return
	}
	http.NotFound(w, r)
}

func (s *PersistentServer) registerDynamic(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOAuthError(w, 405, "invalid_client_metadata", errs.New(errs.InvalidInput, "oauth_method_invalid", "请求方法无效"))
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	var req dynamicRegistrationRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if dec.Decode(&req) != nil {
		writeOAuthError(w, 400, "invalid_client_metadata", errs.New(errs.InvalidInput, "oauth_registration_invalid", "客户端注册数据无效"))
		return
	}
	// 注册可同时声明刷新能力，实际签发刷新令牌仍需用户授权 offline_access。
	sort.Strings(req.GrantTypes)
	validGrants := req.GrantTypes == nil || slices.Equal(req.GrantTypes, []string{"authorization_code"}) ||
		slices.Equal(req.GrantTypes, []string{"authorization_code", "refresh_token"})
	if !validGrants || req.ResponseTypes != nil && !slices.Equal(req.ResponseTypes, []string{"code"}) {
		writeOAuthError(w, 400, "invalid_client_metadata", errs.New(errs.InvalidInput, "oauth_registration_invalid", "客户端注册数据无效"))
		return
	}
	if req.Scope != "" && !slices.Equal(persistentScopes(strings.Fields(req.Scope)), []string{"mcp", "offline_access"}) && req.Scope != "mcp" {
		writeOAuthError(w, 400, "invalid_client_metadata", errs.New(errs.InvalidInput, "oauth_registration_invalid", "客户端注册数据无效"))
		return
	}
	method := req.TokenEndpointAuthMethod
	if method == "" {
		method = "client_secret_basic"
	}
	var template Client
	matches := 0
	for _, candidate := range s.templates {
		if !candidate.AllowRegistration {
			continue
		}
		if matchesRegistration(candidate, req.RedirectURIs) {
			template = candidate
			matches++
		}
	}
	if matches != 1 || (template.SecretSHA256 != "" && method == "none") || (method != "none" && method != "client_secret_basic" && method != "client_secret_post") {
		writeOAuthError(w, 400, "invalid_redirect_uri", errs.New(errs.InvalidInput, "oauth_registration_redirect_invalid", "redirect URI 未获管理员准入"))
		return
	}
	id, err := randomOpaque(18)
	if err != nil {
		writeOAuthError(w, 500, "server_error", errs.New(errs.Unavailable, "oauth_random_unavailable", "无法生成客户端凭据"))
		return
	}
	id = "dyn_" + id
	client := Client{ID: id, Label: req.ClientName, RedirectURIs: slices.Clone(req.RedirectURIs), Scopes: slices.Clone(template.Scopes)}
	if req.Scope != "" {
		client.Scopes = persistentScopes(strings.Fields(req.Scope))
		for _, scope := range client.Scopes {
			if !slices.Contains(template.Scopes, scope) {
				writeOAuthError(w, 400, "invalid_scope", errs.New(errs.InvalidInput, "oauth_registration_scope_invalid", "注册 scope 超出管理员准入"))
				return
			}
		}
	}
	sort.Strings(client.RedirectURIs)
	var secret string
	if method != "none" {
		secret, err = randomOpaque(32)
		if err != nil {
			writeOAuthError(w, 500, "server_error", errs.New(errs.Unavailable, "oauth_random_unavailable", "无法生成客户端凭据"))
			return
		}
		sum := sha256.Sum256([]byte(secret))
		client.SecretSHA256 = hex.EncodeToString(sum[:])
	}
	if reviewGemini(template) {
		client.Label = "Gemini"
		if !s.queueRegistration(client) {
			writeOAuthError(w, 503, "temporarily_unavailable", errs.New(errs.Unavailable, "oauth_review_full", "待审登记已满"))
			return
		}
	} else if err := s.saveRegistration(r.Context(), client, template); err != nil {
		writeOAuthError(w, 500, "server_error", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	resp := map[string]any{"client_id": id, "client_name": client.Label, "redirect_uris": client.RedirectURIs, "grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"}, "token_endpoint_auth_method": method, "scope": strings.Join(client.Scopes, " "), "client_id_issued_at": s.cfg.Now().Unix()}
	if secret != "" {
		resp["client_secret"] = secret
		resp["client_secret_expires_at"] = 0
	}
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *PersistentServer) parseClientAuth(r *http.Request) (persistentClientAuth, error) {
	if hasSensitiveOAuthQuery(r.URL.Query()) {
		return persistentClientAuth{}, errs.New(errs.InvalidInput, "oauth_query_secret_rejected", "OAuth 凭据必须通过 POST 表单或 Basic 认证传递")
	}
	auth := persistentClientAuth{clientID: r.Form.Get("client_id"), secret: r.Form.Get("client_secret"), method: "none"}
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Basic ") {
		id, secret, ok := r.BasicAuth()
		if !ok {
			return auth, errs.New(errs.PermissionDenied, "oauth_client_auth_invalid", "客户端认证失败")
		}
		if auth.clientID != "" && auth.clientID != id {
			return auth, errs.New(errs.PermissionDenied, "oauth_client_auth_invalid", "客户端认证失败")
		}
		auth.clientID = id
		auth.secret = secret
		auth.method = "client_secret_basic"
	} else if auth.secret != "" {
		auth.method = "client_secret_post"
	}
	s.mu.RLock()
	client, ok := s.clients[auth.clientID]
	s.mu.RUnlock()
	if !ok {
		return auth, errs.New(errs.PermissionDenied, "oauth_client_auth_invalid", "客户端认证失败")
	}
	if client.SecretSHA256 == "" {
		if auth.method != "none" {
			return auth, errs.New(errs.PermissionDenied, "oauth_client_auth_invalid", "客户端认证失败")
		}
	} else {
		if auth.method == "none" {
			return auth, errs.New(errs.PermissionDenied, "oauth_client_auth_invalid", "客户端认证失败")
		}
		sum := sha256.Sum256([]byte(auth.secret))
		want, _ := hex.DecodeString(client.SecretSHA256)
		if subtle.ConstantTimeCompare(sum[:], want) != 1 {
			return auth, errs.New(errs.PermissionDenied, "oauth_client_auth_invalid", "客户端认证失败")
		}
	}
	return auth, nil
}

func hasSensitiveOAuthQuery(query url.Values) bool {
	for _, key := range []string{"code", "code_verifier", "client_secret", "refresh_token", "token", "access_token"} {
		if _, ok := query[key]; ok {
			return true
		}
	}
	return false
}

func (s *PersistentServer) exchangeToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOAuthError(w, 405, "invalid_request", errs.New(errs.InvalidInput, "oauth_method_invalid", "请求方法无效"))
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		writeOAuthError(w, 400, "invalid_request", errs.New(errs.InvalidInput, "oauth_request_invalid", "OAuth 请求无效"))
		return
	}
	clientAuth, err := s.parseClientAuth(r)
	if err != nil {
		writeOAuthError(w, 401, "invalid_client", err)
		return
	}
	req := persistentTokenRequest{GrantType: r.Form.Get("grant_type"), Code: r.Form.Get("code"), RefreshToken: r.Form.Get("refresh_token"), ClientID: clientAuth.clientID, RedirectURI: r.Form.Get("redirect_uri"), Verifier: r.Form.Get("code_verifier"), Resource: r.Form.Get("resource")}
	if req.Resource == "" {
		req.Resource = s.cfg.Resource
	}
	if req.Resource != s.cfg.Resource {
		writeOAuthError(w, 400, "invalid_target", errs.New(errs.InvalidInput, "oauth_resource_mismatch", "OAuth resource 不匹配"))
		return
	}
	var result PersistentTokenResponse
	switch req.GrantType {
	case "authorization_code":
		result, err = s.exchangeCode(r.Context(), req)
	case "refresh_token":
		result, err = s.exchangeRefresh(r.Context(), req)
	default:
		err = errs.New(errs.InvalidInput, "oauth_grant_unsupported", "OAuth grant 不支持")
	}
	if err != nil {
		writeOAuthError(w, 400, "invalid_grant", err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(result)
}

func (s *PersistentServer) exchangeCode(ctx context.Context, req persistentTokenRequest) (PersistentTokenResponse, error) {
	var grant, redirect, challenge string
	var expires int64
	var used sql.NullInt64
	err := s.store.DB().QueryRowContext(ctx, `SELECT grant_id,redirect_uri,code_challenge,expires_at,used_at FROM p_oauth_code WHERE code_hash=?`, hashOpaque(req.Code)).Scan(&grant, &redirect, &challenge, &expires, &used)
	if err != nil {
		if err != sql.ErrNoRows {
			return PersistentTokenResponse{}, persistentStorageError(err)
		}
		return PersistentTokenResponse{}, errs.New(errs.PermissionDenied, "oauth_code_invalid", "授权码无效或已使用")
	}
	if used.Valid || expires <= s.cfg.Now().Unix() {
		return PersistentTokenResponse{}, errs.New(errs.PermissionDenied, "oauth_code_invalid", "授权码无效或已使用")
	}
	var clientID, resource, scopes string
	var revoked sql.NullInt64
	err = s.store.DB().QueryRowContext(ctx, `SELECT client_id,resource,scopes,revoked_at FROM p_oauth_grant WHERE id=?`, grant).Scan(&clientID, &resource, &scopes, &revoked)
	if err != nil {
		if err != sql.ErrNoRows {
			return PersistentTokenResponse{}, persistentStorageError(err)
		}
		return PersistentTokenResponse{}, errs.New(errs.PermissionDenied, "oauth_code_invalid", "授权码绑定不匹配")
	}
	if revoked.Valid || clientID != req.ClientID || resource != req.Resource || redirect != req.RedirectURI {
		return PersistentTokenResponse{}, errs.New(errs.PermissionDenied, "oauth_code_invalid", "授权码绑定不匹配")
	}
	digest := sha256.Sum256([]byte(req.Verifier))
	expected := base64.RawURLEncoding.EncodeToString(digest[:])
	if !constantStringEqual(expected, challenge) {
		return PersistentTokenResponse{}, errs.New(errs.PermissionDenied, "oauth_pkce_invalid", "PKCE verifier 不匹配")
	}
	var scopeList []string
	if err := json.Unmarshal([]byte(scopes), &scopeList); err != nil {
		return PersistentTokenResponse{}, persistentStorageError(err)
	}
	access, err := randomOpaque(32)
	if err != nil {
		return PersistentTokenResponse{}, err
	}
	refresh := ""
	if slices.Contains(scopeList, "offline_access") {
		refresh, err = randomOpaque(32)
		if err != nil {
			return PersistentTokenResponse{}, err
		}
	}
	now := s.cfg.Now()
	var response PersistentTokenResponse
	err = s.store.Tx(ctx, func(tx host.Tx) error {
		claimed, e := tx.ExecContext(ctx, `UPDATE p_oauth_code SET used_at=? WHERE code_hash=? AND used_at IS NULL AND expires_at>?`, now.Unix(), hashOpaque(req.Code), now.Unix())
		if e != nil {
			return persistentStorageError(e)
		}
		count, e := claimed.RowsAffected()
		if e != nil {
			return persistentStorageError(e)
		}
		if count != 1 {
			return errs.New(errs.Conflict, "oauth_code_invalid", "授权码已使用或过期")
		}
		if _, e = tx.ExecContext(ctx, `INSERT INTO p_oauth_access(token_hash,grant_id,expires_at) VALUES(?,?,?)`, hashOpaque(access), grant, now.Add(s.cfg.AccessTTL).Unix()); e != nil {
			return persistentStorageError(e)
		}
		if refresh != "" {
			if _, e = tx.ExecContext(ctx, `INSERT INTO p_oauth_refresh(token_hash,grant_id,expires_at) VALUES(?,?,?)`, hashOpaque(refresh), grant, now.Add(s.cfg.RefreshTTL).Unix()); e != nil {
				return persistentStorageError(e)
			}
		}
		response = PersistentTokenResponse{AccessToken: access, RefreshToken: refresh, TokenType: "Bearer", ExpiresIn: int64(s.cfg.AccessTTL.Seconds()), Scope: strings.Join(scopeList, " ")}
		return nil
	})
	return response, err
}

func constantStringEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func (s *PersistentServer) exchangeRefresh(ctx context.Context, req persistentTokenRequest) (PersistentTokenResponse, error) {
	var grant string
	var expires int64
	var revoked sql.NullInt64
	var replaced sql.NullString
	err := s.store.DB().QueryRowContext(ctx, `SELECT grant_id,expires_at,revoked_at,replaced_by FROM p_oauth_refresh WHERE token_hash=?`, hashOpaque(req.RefreshToken)).Scan(&grant, &expires, &revoked, &replaced)
	if err != nil {
		if err != sql.ErrNoRows {
			return PersistentTokenResponse{}, persistentStorageError(err)
		}
		return PersistentTokenResponse{}, errs.New(errs.PermissionDenied, "oauth_refresh_invalid", "刷新令牌无效")
	}
	var clientID, scopes, resource string
	var grantRevoked sql.NullInt64
	err = s.store.DB().QueryRowContext(ctx, `SELECT client_id,scopes,resource,revoked_at FROM p_oauth_grant WHERE id=?`, grant).Scan(&clientID, &scopes, &resource, &grantRevoked)
	if err != nil {
		if err != sql.ErrNoRows {
			return PersistentTokenResponse{}, persistentStorageError(err)
		}
		return PersistentTokenResponse{}, errs.New(errs.PermissionDenied, "oauth_refresh_invalid", "刷新令牌绑定不匹配")
	}
	if clientID != req.ClientID || resource != req.Resource || grantRevoked.Valid {
		return PersistentTokenResponse{}, errs.New(errs.PermissionDenied, "oauth_refresh_invalid", "刷新令牌绑定不匹配")
	}
	if replaced.Valid {
		if err := s.store.Tx(ctx, func(tx host.Tx) error {
			_, e := tx.ExecContext(ctx, `UPDATE p_oauth_grant SET revoked_at=coalesce(revoked_at,?) WHERE id=?`, s.cfg.Now().Unix(), grant)
			if e != nil {
				return persistentStorageError(e)
			}
			return nil
		}); err != nil {
			return PersistentTokenResponse{}, err
		}
		return PersistentTokenResponse{}, errs.New(errs.PermissionDenied, "oauth_refresh_reuse", "刷新令牌重复使用，授权已撤销")
	}
	if revoked.Valid || expires <= s.cfg.Now().Unix() {
		return PersistentTokenResponse{}, errs.New(errs.PermissionDenied, "oauth_refresh_invalid", "刷新令牌已过期或撤销")
	}
	access, err := randomOpaque(32)
	if err != nil {
		return PersistentTokenResponse{}, err
	}
	refresh, err := randomOpaque(32)
	if err != nil {
		return PersistentTokenResponse{}, err
	}
	now := s.cfg.Now()
	var resp PersistentTokenResponse
	reuseDetected := false
	err = s.store.Tx(ctx, func(tx host.Tx) error {
		res, e := tx.ExecContext(ctx, `UPDATE p_oauth_refresh SET replaced_by=? WHERE token_hash=? AND replaced_by IS NULL AND revoked_at IS NULL`, hashOpaque(refresh), hashOpaque(req.RefreshToken))
		if e != nil {
			return persistentStorageError(e)
		}
		n, e := res.RowsAffected()
		if e != nil {
			return persistentStorageError(e)
		}
		if n != 1 {
			var replacedBy sql.NullString
			if e = tx.QueryRowContext(ctx, `SELECT replaced_by FROM p_oauth_refresh WHERE token_hash=?`, hashOpaque(req.RefreshToken)).Scan(&replacedBy); e != nil {
				return persistentStorageError(e)
			}
			if replacedBy.Valid {
				if _, e = tx.ExecContext(ctx, `UPDATE p_oauth_grant SET revoked_at=coalesce(revoked_at,?) WHERE id=?`, now.Unix(), grant); e != nil {
					return persistentStorageError(e)
				}
				reuseDetected = true
				return nil
			}
			return errs.New(errs.Conflict, "oauth_refresh_race", "刷新令牌已被使用")
		}
		if _, e = tx.ExecContext(ctx, `INSERT INTO p_oauth_access(token_hash,grant_id,expires_at) VALUES(?,?,?)`, hashOpaque(access), grant, now.Add(s.cfg.AccessTTL).Unix()); e != nil {
			return persistentStorageError(e)
		}
		if _, e = tx.ExecContext(ctx, `INSERT INTO p_oauth_refresh(token_hash,grant_id,expires_at) VALUES(?,?,?)`, hashOpaque(refresh), grant, now.Add(s.cfg.RefreshTTL).Unix()); e != nil {
			return persistentStorageError(e)
		}
		var ss []string
		if json.Unmarshal([]byte(scopes), &ss) != nil {
			return persistentStorageError(fmt.Errorf("invalid stored scope"))
		}
		resp = PersistentTokenResponse{AccessToken: access, RefreshToken: refresh, TokenType: "Bearer", ExpiresIn: int64(s.cfg.AccessTTL.Seconds()), Scope: strings.Join(ss, " ")}
		return nil
	})
	if err == nil && reuseDetected {
		return PersistentTokenResponse{}, errs.New(errs.PermissionDenied, "oauth_refresh_reuse", "刷新令牌重复使用，授权已撤销")
	}
	return resp, err
}

func (s *PersistentServer) revokeToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOAuthError(w, 405, "invalid_request", errs.New(errs.InvalidInput, "oauth_method_invalid", "请求方法无效"))
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if r.ParseForm() != nil {
		writeOAuthError(w, 400, "invalid_request", errs.New(errs.InvalidInput, "oauth_request_invalid", "OAuth 请求无效"))
		return
	}
	auth, err := s.parseClientAuth(r)
	if err != nil {
		writeOAuthError(w, 401, "invalid_client", err)
		return
	}
	token := r.Form.Get("token")
	hash := hashOpaque(token)
	var grant string
	err = s.store.DB().QueryRowContext(r.Context(), `SELECT grant_id FROM p_oauth_access WHERE token_hash=? UNION SELECT grant_id FROM p_oauth_refresh WHERE token_hash=?`, hash, hash).Scan(&grant)
	if err != nil && err != sql.ErrNoRows {
		writeOAuthError(w, 500, "server_error", persistentStorageError(err))
		return
	}
	if grant != "" {
		var clientID string
		if err := s.store.DB().QueryRowContext(r.Context(), `SELECT client_id FROM p_oauth_grant WHERE id=?`, grant).Scan(&clientID); err != nil {
			writeOAuthError(w, 500, "server_error", persistentStorageError(err))
			return
		}
		if clientID == auth.clientID {
			if _, err := s.store.DB().ExecContext(r.Context(), `UPDATE p_oauth_grant SET revoked_at=coalesce(revoked_at,?) WHERE id=?`, s.cfg.Now().Unix(), grant); err != nil {
				writeOAuthError(w, 500, "server_error", persistentStorageError(err))
				return
			}
		}
	}
	w.WriteHeader(http.StatusOK)
}

func (s *PersistentServer) saveRegistration(ctx context.Context, client, template Client) error {
	redirects, _ := json.Marshal(client.RedirectURIs)
	scopes, _ := json.Marshal(client.Scopes)
	allow := 0
	if template.AllowRegistration {
		allow = 1
	}
	fingerprint := registrationFingerprint(template)
	_, err := s.store.DB().ExecContext(ctx, `INSERT INTO p_oauth_client(id,label,secret_sha256,redirect_uris,scopes,allow_registration,is_dynamic,template_client,template_fingerprint,active,updated_at) VALUES(?,?,?,?,?,?,1,?,?,1,?)`, client.ID, client.Label, nullable(client.SecretSHA256), string(redirects), string(scopes), allow, template.ID, fingerprint, s.cfg.Now().Unix())
	if err != nil {
		return persistentStorageError(err)
	}
	s.mu.Lock()
	s.clients[client.ID] = client
	s.mu.Unlock()
	return nil
}
