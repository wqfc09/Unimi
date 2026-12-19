package restic

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/roles/snapshot"
)

type OAuthAccess struct {
	// ExpiresAt is Unix seconds only; the bearer itself never crosses this seam.
	ExpiresAt int64 `json:"expires_at"`
}

// Validate checks a short-lived access capability at the provider boundary.
// A zero expiry is never treated as an indefinitely valid token.
func (a OAuthAccess) Validate(now time.Time) error {
	if a.ExpiresAt <= 0 {
		return errs.New(errs.InvalidInput, "oauth_access_expiry_invalid", "OAuth access capability 缺少有效过期时间")
	}
	if now.IsZero() {
		now = time.Now()
	}
	if a.ExpiresAt <= now.Unix() {
		return errs.New(errs.PermissionDenied, "oauth_access_expired", "OAuth access capability 已过期")
	}
	return nil
}

// Fresh reports whether the capability remains usable for the requested skew.
// Callers use skew to avoid starting a long rclone operation with a token that
// expires during startup.
func (a OAuthAccess) Fresh(now time.Time, skew time.Duration) bool {
	if skew < 0 || a.ExpiresAt <= 0 {
		return false
	}
	if now.IsZero() {
		now = time.Now()
	}
	return time.Unix(a.ExpiresAt, 0).After(now.Add(skew))
}

// OAuthDiscovery is provider metadata fetched from an issuer. Core only
// carries these endpoints; a plugin owns HTTP, PKCE and device-flow details.
type OAuthDiscovery struct {
	Issuer                string   `json:"issuer"`
	AuthorizationEndpoint string   `json:"authorization_endpoint"`
	TokenEndpoint         string   `json:"token_endpoint"`
	DeviceEndpoint        string   `json:"device_authorization_endpoint,omitempty"`
	CodeChallengeMethods  []string `json:"code_challenge_methods_supported,omitempty"`
}

// OAuthDiscoveryProvider keeps issuer discovery out of Core and vendor code.
type OAuthDiscoveryProvider interface {
	Discover(context.Context, string) (OAuthDiscovery, error)
}

func ValidateOAuthDiscovery(d OAuthDiscovery) error {
	if d.Issuer == "" || d.AuthorizationEndpoint == "" || d.TokenEndpoint == "" {
		return errs.New(errs.InvalidInput, "oauth_discovery_invalid", "OAuth issuer 元数据缺少必要端点")
	}
	for _, endpoint := range []string{d.Issuer, d.AuthorizationEndpoint, d.TokenEndpoint} {
		parsed, err := url.Parse(endpoint)
		if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
			return errs.New(errs.InvalidInput, "oauth_discovery_invalid", "OAuth discovery 端点必须是无凭据查询串的 HTTPS 地址")
		}
	}
	if d.DeviceEndpoint != "" {
		parsed, err := url.Parse(d.DeviceEndpoint)
		if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
			return errs.New(errs.InvalidInput, "oauth_discovery_invalid", "OAuth device endpoint 必须是 HTTPS 地址")
		}
	}
	if len(d.CodeChallengeMethods) > 0 {
		found := false
		for _, method := range d.CodeChallengeMethods {
			if method == "S256" {
				found = true
				break
			}
		}
		if !found {
			return errs.New(errs.Precondition, "oauth_pkce_unavailable", "OAuth provider 未声明 S256 PKCE")
		}
	}
	return nil
}

// OAuthFlowHooks are optional plugin-owned hooks for PKCE/device flows. They
// receive no refresh secret and may be left nil when a trusted node already
// has an authorization grant.
type OAuthFlowHooks struct {
	BeginPKCE   func(context.Context, OAuthProviderConfig, string) error
	BeginDevice func(context.Context, OAuthProviderConfig) error
}

// SecretAccessEvent is metadata-only. Secret bytes and access tokens must not
// be placed in this event; the trusted node persists it through its audit sink.
type SecretAccessEvent struct {
	Node      string
	Principal string
	Ref       string
	Decision  string
}

type SecretAccessAuditor interface {
	RecordSecretAccess(context.Context, SecretAccessEvent) error
}

type OAuthProviderConfig struct {
	Issuer     string
	ClientID   string
	Scopes     []string
	Audience   string
	RefreshRef string
	Node       string
	Principal  string
}

type TokenExchange interface {
	Exchange(context.Context, OAuthProviderConfig, []byte) (time.Time, error)
}

// OAuthTokenSource is the Secret backend seam. Implementations return the
// short-lived token directly to a trusted rclone/restic process; callers must
// never serialize or include its value in capabilities, offers, or logs.
type OAuthTokenSource interface {
	Exchange(context.Context, string) (OAuthAccess, error)
}

// TrustedNodeOAuthAdapter reads a refresh token only through SecretReader.
// The actual provider exchange is intentionally injected, keeping OAuth SDK
// knowledge out of Core and preventing tokens from entering wire contracts.
type TrustedNodeOAuthAdapter struct {
	Secrets          host.SecretReader
	Config           OAuthProviderConfig
	ExchangeProvider TokenExchange
	Audit            SecretAccessAuditor
}

func (a TrustedNodeOAuthAdapter) Exchange(ctx context.Context, ref string) (OAuthAccess, error) {
	if a.Secrets == nil || !validSecretRef(ref) || a.Config.RefreshRef != ref || a.Config.Issuer == "" || a.Config.ClientID == "" || a.Config.Audience == "" || len(a.Config.Scopes) == 0 || a.Config.Node == "" || a.Config.Principal == "" {
		return OAuthAccess{}, errs.New(errs.Precondition, "oauth_secret_unavailable", "OAuth refresh secret 未绑定 trusted node")
	}
	if a.Audit == nil {
		return OAuthAccess{}, errs.New(errs.Precondition, "oauth_audit_unavailable", "OAuth 取秘审计未绑定")
	}
	if err := a.Audit.RecordSecretAccess(ctx, SecretAccessEvent{Node: a.Config.Node, Principal: a.Config.Principal, Ref: ref, Decision: "requested"}); err != nil {
		return OAuthAccess{}, errs.Wrap(err, errs.Unavailable, "oauth_audit_unavailable", "无法记录 OAuth 取秘审计")
	}
	refresh, err := a.Secrets.Get(ctx, ref)
	if err != nil {
		return OAuthAccess{}, err
	}
	if len(refresh) == 0 {
		return OAuthAccess{}, errs.New(errs.Precondition, "oauth_secret_unavailable", "OAuth refresh secret 为空")
	}
	if a.ExchangeProvider == nil {
		return OAuthAccess{}, errs.New(errs.Unavailable, "oauth_exchange_unavailable", "OAuth provider exchange 尚未接入")
	}
	expires, err := a.ExchangeProvider.Exchange(ctx, a.Config, append([]byte(nil), refresh...))
	for i := range refresh {
		refresh[i] = 0
	}
	if err != nil {
		return OAuthAccess{}, err
	}
	// The provider controls its clock and may return a test or simulated
	// capability. Callers that are about to start work must call Validate/Fresh
	// with their current clock before materializing rclone configuration.
	return OAuthAccess{ExpiresAt: expires.Unix()}, nil
}

// PrepareEphemeralConfig writes a caller-produced rclone config to a private
// temporary file. The returned cleanup must be called immediately after the
// child process exits; no path or contents are included in Offers/logs.
func PrepareEphemeralConfig(dir string, content []byte) (string, func(), error) {
	if dir == "" {
		dir = os.TempDir()
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", nil, err
	}
	f, err := os.CreateTemp(dir, "unimi-rclone-*.conf")
	if err != nil {
		return "", nil, err
	}
	path := f.Name()
	if err := f.Chmod(0600); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", nil, err
	}
	if _, err := f.Write(content); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", nil, err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return "", nil, err
	}
	return filepath.Clean(path), func() { _ = os.Remove(path) }, nil
}

// PrepareEphemeralConfigUntil refuses to materialize an already expired
// short-lived access capability and otherwise uses the same 0600 cleanup path.
func PrepareEphemeralConfigUntil(dir string, content []byte, expiresAt, now time.Time) (string, func(), error) {
	if !expiresAt.After(now) {
		return "", nil, errs.New(errs.PermissionDenied, "oauth_access_expired", "短期访问通行证已过期")
	}
	return PrepareEphemeralConfig(dir, content)
}

func SelectRemoteRoute(route RemoteRoute) error {
	switch route {
	case RouteDirect:
		return nil
	case RouteTailscale, RouteCFTunnel:
		return errs.New(errs.Unavailable, "remote_route_unavailable", "该远端 route 尚未接入运行时中转")
	default:
		return errs.New(errs.InvalidInput, "remote_route_invalid", "远端 route 无效")
	}
}

type RemoteRoute string

const (
	RouteDirect    RemoteRoute = "direct"
	RouteTailscale RemoteRoute = "tailscale"
	RouteCFTunnel  RemoteRoute = "cf-tunnel"
)

// RemoteCapability is a diagnostic seam. OAuth is represented only by a
// secret:// reference and is never returned as a token.
type RemoteCapability struct {
	Route      RemoteRoute `json:"route"`
	OAuthRef   string      `json:"oauth_ref,omitempty"`
	Read       bool        `json:"read"`
	AppendOnly bool        `json:"append_only"`
}

func (s *Store) Capability(ws string) (RemoteCapability, error) {
	repo, err := s.repository(ws)
	if err != nil {
		return RemoteCapability{}, err
	}
	if !isRemoteRepository(repo.Path) {
		return RemoteCapability{Route: RouteDirect, Read: true, AppendOnly: repo.Access == "append-only"}, nil
	}
	route := RemoteRoute(repo.Route)
	if route == "" {
		route = RouteDirect
	}
	return RemoteCapability{Route: route, Read: true, AppendOnly: repo.Access == "append-only"}, nil
}

// RetentionCandidates returns old snapshots as a pure provider observation;
// deletion remains a separate authorized operation.
func (s *Store) RetentionCandidates(ctx context.Context, ws string, keep int) ([]snapshot.SnapInfo, error) {
	if keep < 0 {
		return nil, errs.New(errs.InvalidInput, "retention_keep_invalid", "保留数量不能为负")
	}
	items, err := s.List(ctx, ws)
	if err != nil {
		return nil, err
	}
	sort.Slice(items, func(i, j int) bool { return items[i].CreatedAt.After(items[j].CreatedAt) })
	if keep >= len(items) {
		return nil, nil
	}
	return items[keep:], nil
}

// RetentionPlan is a provider-neutral cleanup preview. It contains only
// snapshot IDs; applying it remains a separate authorized mutation.
type RetentionPlan struct {
	Workspace  string
	Keep       int
	Candidates []string
}

func (s *Store) PlanCleanup(ctx context.Context, ws string, keep int) (RetentionPlan, error) {
	if keep < 0 {
		return RetentionPlan{}, errs.New(errs.InvalidInput, "retention_keep_invalid", "保留数量不能为负")
	}
	repo, err := s.repository(ws)
	if err != nil {
		return RetentionPlan{}, err
	}
	if repo.Access == "append-only" {
		return RetentionPlan{}, errs.New(errs.PermissionDenied, "repository_append_only", "append-only restic 存放位置禁止清理")
	}
	items, err := s.RetentionCandidates(ctx, ws, keep)
	if err != nil {
		return RetentionPlan{}, err
	}
	plan := RetentionPlan{Workspace: ws, Keep: keep, Candidates: make([]string, 0, len(items))}
	for _, item := range items {
		plan.Candidates = append(plan.Candidates, item.Snapshot)
	}
	return plan, nil
}

func (s *Store) Cleanup(ctx context.Context, ws string, keep int) error {
	repo, err := s.writableRepository(ws)
	if err != nil {
		return err
	}
	if repo.Access == "append-only" {
		return errs.New(errs.PermissionDenied, "repository_append_only", "append-only restic 存放位置禁止清理")
	}
	items, err := s.RetentionCandidates(ctx, ws, keep)
	if err != nil {
		return err
	}
	for _, item := range items {
		if err := s.Forget(ctx, ws, item.Snapshot); err != nil {
			return err
		}
	}
	return nil
}
