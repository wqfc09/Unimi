package authz

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
)

// AgentTokenOptions 只供可信组装层使用，不注册为 HTTP 或业务操作输入。
type AgentTokenOptions struct {
	Thread    string
	Workspace string
	ExpiresAt time.Time
}

// AgentRunAuthorization 要求组装层核验已持久线程、原启动 Work、用户及精确工作区。
// Principal、Client 均取自当前有效凭据，不能由请求正文提供。
type AgentRunAuthorization struct {
	Thread    string
	Workspace string
	Principal string
	Client    string
}

// AgentTokenIssuer 持有组装层私有的 Run 核验器；普通 Tokens.Issue 无法设置线程绑定。
type AgentTokenIssuer struct {
	tokens *Tokens
	check  func(context.Context, AgentRunAuthorization) error
}

func NewAgentTokenIssuer(tokens *Tokens, check func(context.Context, AgentRunAuthorization) error) *AgentTokenIssuer {
	return &AgentTokenIssuer{tokens: tokens, check: check}
}

// Issue 将线程作为来源绑定；风险与期限收敛到原客户端，来源不增加权限。
func (i *AgentTokenIssuer) Issue(ctx context.Context, in AgentTokenOptions) (IssuedToken, error) {
	if i.check == nil {
		return IssuedToken{}, errs.New(errs.Precondition, "agent_run_authorization_unavailable", "尚未接入可信Agent运行授权")
	}
	if kind, _, err := ids.Parse(in.Thread); err != nil || kind != ids.KindThread {
		return IssuedToken{}, errs.New(errs.InvalidInput, "agent_thread_required", "Agent凭据需要完整线程编号")
	}
	if in.Workspace == "" || in.ExpiresAt.IsZero() || in.ExpiresAt.UnixMilli() <= time.Now().UnixMilli() {
		return IssuedToken{}, errs.New(errs.InvalidInput, "agent_token_scope_required", "Agent凭据需要精确工作区及未来过期时间")
	}
	t := i.tokens
	var issued IssuedToken
	err := t.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		p := Identity(ctx)
		if p.ID == "" || p.Client == "" || p.ViaNode != "" {
			return tokenDenied("agent_token_local_client_required")
		}
		if err := t.workspace(ctx, tx, in.Workspace); err != nil {
			return err
		}
		var scopes []TokenScope
		if p.TokenHash != "" {
			current, originalScopes, err := t.current(ctx, tx, p)
			if err != nil {
				return err
			}
			p = current
			var expiry int64
			if err := tx.QueryRowContext(ctx, `SELECT expires_at FROM authz_token WHERE hash=?`, p.TokenHash).Scan(&expiry); err != nil {
				return err
			}
			if in.ExpiresAt.UnixMilli() > expiry {
				in.ExpiresAt = time.UnixMilli(expiry)
			}
			scopes, err = t.sessionScopes(p, originalScopes, in.Workspace)
			if err != nil {
				return err
			}
		} else {
			var owner bool
			var profile string
			err := tx.QueryRowContext(ctx, `SELECT p.is_owner,c.run_profile FROM authz_client c JOIN authz_principal p ON p.id=c.principal WHERE c.id=? AND c.principal=? AND c.auth_kind='local' AND c.revoked_at IS NULL AND c.agent_thread IS NULL`, p.Client, p.ID).Scan(&owner, &profile)
			if errors.Is(err, sql.ErrNoRows) {
				return tokenDenied("agent_token_local_client_required")
			}
			if err != nil {
				return err
			}
			if profile != "default" && profile != "read_only" {
				return tokenDenied("token_profile_unavailable")
			}
			p.Access.Owner = p.Access.Owner && owner
			p.Access.ReadOnly = p.Access.ReadOnly || profile == "read_only"
			risks := []op.Risk{op.RiskRead}
			if p.Access.Owner && !p.Access.ReadOnly {
				risks = append(risks, op.RiskWrite, op.RiskExec)
			}
			scopes = []TokenScope{{Workspace: in.Workspace, Risk: risks}}
		}
		if err := i.check(WithPrincipal(ctx, p), AgentRunAuthorization{Thread: in.Thread, Workspace: in.Workspace, Principal: p.ID, Client: p.Client}); err != nil {
			return err
		}
		profile := "default"
		if p.Access.ReadOnly {
			profile = "read_only"
		}
		var err error
		issued, err = t.issue(ctx, tx, p.ID, "agent@"+in.Thread, profile, scopes, in.ExpiresAt, in.Thread, false)
		return err
	})
	if err != nil {
		return IssuedToken{}, err
	}
	return issued, nil
}
