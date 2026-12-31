package authz

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/store"
)

// TokenScope 沿用持久scope格式；Workspace与Node必须恰有一项。
type TokenScope struct {
	Workspace string    `json:"workspace,omitempty"`
	Node      string    `json:"node,omitempty"`
	Risk      []op.Risk `json:"risk"`
}

// TokenIssueOptions 用于私有客户端管理入口，不注册为公开业务操作的Input。
type TokenIssueOptions struct {
	Label      string       `json:"label"`
	Principal  string       `json:"principal,omitempty"`
	RunProfile string       `json:"run_profile"`
	Scopes     []TokenScope `json:"scopes"`
	ExpiresAt  time.Time    `json:"expires_at"`
}
type TokenClient struct {
	ID          string       `json:"client"`
	Principal   string       `json:"principal"`
	Label       string       `json:"label"`
	RunProfile  string       `json:"run_profile"`
	Scopes      []TokenScope `json:"scopes"`
	ExpiresAt   int64        `json:"expires_at"`
	RevokedAt   *int64       `json:"revoked_at"`
	AgentThread string       `json:"agent_thread,omitempty"`
}

// IssuedToken 只能通过调用方专用no-store入口交付一次，不得写普通操作结果缓存。
type IssuedToken struct {
	Key    string      `json:"key"`
	Client TokenClient `json:"client"`
}
type Tokens struct {
	state *store.Store
	node  string
}

func NewTokens(state *store.Store, node string) *Tokens { return &Tokens{state: state, node: node} }

func tokenDenied(reason string) error {
	return errs.New(errs.PermissionDenied, reason, "API key身份或范围不允许此操作")
}
func (t *Tokens) localOwner(ctx context.Context, tx *sql.Tx) error {
	p := Identity(ctx)
	if p.ID == "" || p.Client == "" || p.ViaNode != "" || p.TokenHash != "" || !p.Access.Owner || p.Access.ReadOnly {
		return tokenDenied("local_owner_required")
	}
	var owner bool
	var kind, profile string
	err := tx.QueryRowContext(ctx, `SELECT p.is_owner,c.auth_kind,c.run_profile FROM authz_client c JOIN authz_principal p ON p.id=c.principal WHERE c.id=? AND p.id=? AND c.revoked_at IS NULL`, p.Client, p.ID).Scan(&owner, &kind, &profile)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (!owner || kind != "local" || profile != "default") {
		return tokenDenied("local_owner_required")
	}
	return err
}

func (t *Tokens) workspace(ctx context.Context, tx *sql.Tx, id string) error {
	var found int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM res_workspace WHERE id=? AND authority_node=? AND state='active'`, id, t.node).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return tokenDenied("token_workspace_unavailable")
	}
	return err
}

func (t *Tokens) scopes(ctx context.Context, tx *sql.Tx, input []TokenScope) ([]TokenScope, error) {
	if len(input) == 0 {
		return nil, errs.New(errs.InvalidInput, "token_scope_required", "必须显式指定至少一个API key范围")
	}
	result := make([]TokenScope, 0, len(input))
	for _, scope := range input {
		if (scope.Workspace == "") == (scope.Node == "") || len(scope.Risk) == 0 {
			return nil, errs.New(errs.InvalidInput, "invalid_token_scope", "每项范围必须恰有workspace或node，并显式给出risk")
		}
		if scope.Workspace != "" {
			kind, _, err := ids.Parse(scope.Workspace)
			if err != nil || kind != ids.KindWorkspace {
				return nil, errs.New(errs.InvalidInput, "invalid_token_workspace", "令牌需要完整工作区编号")
			}
			if err := t.workspace(ctx, tx, scope.Workspace); err != nil {
				return nil, err
			}
		} else if scope.Node != t.node && scope.Node != "*" {
			return nil, errs.New(errs.InvalidInput, "invalid_token_node", "令牌节点范围只能是本机或*")
		}
		risks := []op.Risk{}
		for _, risk := range scope.Risk {
			switch risk {
			case op.RiskRead, op.RiskWrite, op.RiskExec:
			default:
				return nil, errs.New(errs.InvalidInput, "invalid_token_risk", "令牌只允许read、write、exec")
			}
		}
		for _, risk := range []op.Risk{op.RiskRead, op.RiskWrite, op.RiskExec} {
			if slices.Contains(scope.Risk, risk) {
				risks = append(risks, risk)
			}
		}
		result = append(result, TokenScope{Workspace: scope.Workspace, Node: scope.Node, Risk: risks})
	}
	return result, nil
}

// Issue 为新客户端生成256位随机key，只持久化SHA256。
func (t *Tokens) Issue(ctx context.Context, in TokenIssueOptions) (IssuedToken, error) {
	return t.issueClient(ctx, in, false)
}

// IssueBrowser 仅用于本机主人签发的一次性登录链接。前缀参与令牌摘要，普通 Key 不能改装成会话。
func (t *Tokens) IssueBrowser(ctx context.Context, in TokenIssueOptions) (IssuedToken, error) {
	return t.issueClient(ctx, in, true)
}

func (t *Tokens) issueClient(ctx context.Context, in TokenIssueOptions, browser bool) (IssuedToken, error) {
	if strings.TrimSpace(in.Label) == "" || in.ExpiresAt.IsZero() || in.ExpiresAt.UnixMilli() <= time.Now().UnixMilli() {
		return IssuedToken{}, errs.New(errs.InvalidInput, "invalid_token_expiry_or_label", "客户端需要名称及明确的未来过期时间")
	}
	if in.RunProfile == "" {
		in.RunProfile = "default"
	}
	if in.RunProfile != "default" && in.RunProfile != "read_only" {
		return IssuedToken{}, errs.New(errs.InvalidInput, "invalid_token_profile", "API key仅支持default或read_only运行配置")
	}
	var issued IssuedToken
	err := t.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := t.localOwner(ctx, tx); err != nil {
			return err
		}
		principal := in.Principal
		if principal == "" {
			principal = Identity(ctx).ID
		}
		var owner bool
		if err := tx.QueryRowContext(ctx, `SELECT is_owner FROM authz_principal WHERE id=?`, principal).Scan(&owner); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return tokenDenied("principal_unknown")
			}
			return err
		}
		scopes, err := t.scopes(ctx, tx, in.Scopes)
		if err != nil {
			return err
		}
		for _, scope := range scopes {
			for _, risk := range scope.Risk {
				if risk != op.RiskRead && (!owner || in.RunProfile == "read_only") {
					return tokenDenied("token_profile_scope_exceeded")
				}
			}
		}
		issued, err = t.issue(ctx, tx, principal, in.Label, in.RunProfile, scopes, in.ExpiresAt, "", browser)
		if err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return IssuedToken{}, err
	}
	return issued, nil
}

func (t *Tokens) issue(ctx context.Context, tx *sql.Tx, principal, label, profile string, scopes []TokenScope, expiry time.Time, thread string, browser bool) (IssuedToken, error) {
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return IssuedToken{}, errs.New(errs.Unavailable, "token_random_unavailable", "无法生成API key")
	}
	key := base64.RawURLEncoding.EncodeToString(secret)
	clear(secret)
	if browser {
		key = "web." + key
	}
	client := TokenClient{ID: string(ids.NewClient()), Principal: principal, Label: label, RunProfile: profile, Scopes: scopes, ExpiresAt: expiry.UnixMilli(), AgentThread: thread}
	encoded, err := json.Marshal(scopes)
	if err != nil {
		return IssuedToken{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO authz_client(id,principal,label,auth_kind,run_profile,created_at,agent_thread) VALUES(?,?,?,'api_key',?,?,?)`, client.ID, principal, label, profile, time.Now().UnixMilli(), nullable(thread)); err != nil {
		return IssuedToken{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO authz_token(hash,client,scopes,expires_at) VALUES(?,?,?,?)`, tokenHash(key), client.ID, string(encoded), client.ExpiresAt); err != nil {
		return IssuedToken{}, err
	}
	return IssuedToken{Key: key, Client: client}, nil
}

func tokenHash(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

func (t *Tokens) List(ctx context.Context) ([]TokenClient, error) {
	result := []TokenClient{}
	err := t.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := t.localOwner(ctx, tx); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT c.id,c.principal,c.label,c.run_profile,t.scopes,t.expires_at,coalesce(c.revoked_at,t.revoked_at),coalesce(c.agent_thread,'') FROM authz_client c JOIN authz_token t ON t.client=c.id WHERE c.auth_kind='api_key' ORDER BY c.created_at,c.id`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var c TokenClient
			var raw string
			if err := rows.Scan(&c.ID, &c.Principal, &c.Label, &c.RunProfile, &raw, &c.ExpiresAt, &c.RevokedAt, &c.AgentThread); err != nil {
				return err
			}
			if err := json.Unmarshal([]byte(raw), &c.Scopes); err != nil {
				return errs.New(errs.Unavailable, "token_record_invalid", "令牌范围记录无法读取")
			}
			result = append(result, c)
		}
		return rows.Err()
	})
	return result, err
}

func (t *Tokens) Revoke(ctx context.Context, client string) error {
	return t.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := t.localOwner(ctx, tx); err != nil {
			return err
		}
		var kind string
		if err := tx.QueryRowContext(ctx, `SELECT auth_kind FROM authz_client WHERE id=?`, client).Scan(&kind); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return errs.New(errs.NotFound, "client_not_found", "API key客户端不存在")
			}
			return err
		}
		if kind != "api_key" {
			return errs.New(errs.InvalidInput, "api_key_client_required", "这里只能撤销API key客户端")
		}
		now := time.Now().UnixMilli()
		if _, err := tx.ExecContext(ctx, `UPDATE authz_client SET revoked_at=coalesce(revoked_at,?) WHERE id=?`, now, client); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE authz_token SET revoked_at=coalesce(revoked_at,?) WHERE client=?`, now, client)
		return err
	})
}

func (t *Tokens) identity(ctx context.Context, tx *sql.Tx, hash string) (Principal, []TokenScope, error) {
	var p Principal
	var profile, raw string
	err := tx.QueryRowContext(ctx, `SELECT p.id,p.is_owner,c.id,c.run_profile,t.scopes,coalesce(c.agent_thread,'') FROM authz_token t JOIN authz_client c ON c.id=t.client JOIN authz_principal p ON p.id=c.principal WHERE t.hash=? AND t.revoked_at IS NULL AND t.expires_at>? AND c.revoked_at IS NULL AND c.auth_kind='api_key'`, hash, time.Now().UnixMilli()).Scan(&p.ID, &p.Access.Owner, &p.Client, &profile, &raw, &p.AgentThread)
	if errors.Is(err, sql.ErrNoRows) {
		return Principal{}, nil, tokenDenied("token_invalid_or_expired")
	}
	if err != nil {
		return Principal{}, nil, err
	}
	if profile != "default" && profile != "read_only" {
		return Principal{}, nil, tokenDenied("token_profile_unavailable")
	}
	var scopes []TokenScope
	if json.Unmarshal([]byte(raw), &scopes) != nil {
		return Principal{}, nil, errs.New(errs.Unavailable, "token_record_invalid", "令牌范围记录无法读取")
	}
	p.TokenHash = hash
	p.Access.ReadOnly = profile == "read_only"
	return p, scopes, nil
}

// Authenticate 不读取请求自报的身份或权限，只绑定当前有效的数据库记录。
func (t *Tokens) Authenticate(ctx context.Context, key string) (Principal, error) {
	if key == "" {
		return Principal{}, tokenDenied("token_required")
	}
	var p Principal
	err := t.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		p, _, err = t.identity(ctx, tx, tokenHash(key))
		return err
	})
	return p, err
}

// RevokeSelf 撤销当前请求所用令牌的客户端（浏览器登出）；只作用于调用者自己。
func (t *Tokens) RevokeSelf(ctx context.Context) error {
	p := Identity(ctx)
	if p.TokenHash == "" || p.Client == "" {
		return tokenDenied("token_required")
	}
	return t.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var client string
		err := tx.QueryRowContext(ctx, `SELECT c.id FROM authz_token t JOIN authz_client c ON c.id=t.client WHERE t.hash=? AND c.id=? AND c.auth_kind='api_key'`, p.TokenHash, p.Client).Scan(&client)
		if errors.Is(err, sql.ErrNoRows) {
			return tokenDenied("token_invalid_or_expired")
		}
		if err != nil {
			return err
		}
		now := time.Now().UnixMilli()
		if _, err := tx.ExecContext(ctx, `UPDATE authz_client SET revoked_at=coalesce(revoked_at,?) WHERE id=?`, now, client); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE authz_token SET revoked_at=coalesce(revoked_at,?) WHERE client=?`, now, client)
		return err
	})
}

// DelegatedClientIdentity 重新读取授权所用客户端的当前身份。OAuth 的 access token
// 只在 MCP 入口验证；业务操作仍沿用既有客户端的范围、到期与撤销判断。
func (t *Tokens) DelegatedClientIdentity(ctx context.Context, subject, client string) (Principal, error) {
	var p Principal
	err := t.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var hash string
		err := tx.QueryRowContext(ctx, `SELECT t.hash FROM authz_token t JOIN authz_client c ON c.id=t.client
           WHERE c.id=? AND c.principal=? AND c.auth_kind='api_key' AND c.agent_thread IS NULL
           AND t.revoked_at IS NULL AND t.expires_at>? AND c.revoked_at IS NULL`, client, subject, time.Now().UnixMilli()).Scan(&hash)
		if errors.Is(err, sql.ErrNoRows) {
			return tokenDenied("delegating_client_expired_or_revoked")
		}
		if err != nil {
			return err
		}
		p, _, err = t.identity(ctx, tx, hash)
		return err
	})
	return p, err
}
