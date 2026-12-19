package authz

import (
	"context"
	"database/sql"
	"slices"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/op"
)

// ScopedPolicy 在既有本机/节点授权之上增加令牌范围，每次请求重读撤销与权限。
type ScopedPolicy struct {
	tokens *Tokens
	base   Authorizer
}

func NewScopedPolicy(tokens *Tokens, base Authorizer) *ScopedPolicy {
	return &ScopedPolicy{tokens: tokens, base: base}
}

func (t *Tokens) current(ctx context.Context, tx *sql.Tx, bound Principal) (Principal, []TokenScope, error) {
	if bound.TokenHash == "" || bound.ViaNode != "" {
		return Principal{}, nil, tokenDenied("token_identity_required")
	}
	current, scopes, err := t.identity(ctx, tx, bound.TokenHash)
	if err != nil {
		return Principal{}, nil, err
	}
	if current.ID != bound.ID || current.Client != bound.Client || current.AgentThread != bound.AgentThread {
		return Principal{}, nil, tokenDenied("token_identity_mismatch")
	}
	current.Access.Owner = current.Access.Owner && bound.Access.Owner
	current.Access.ReadOnly = current.Access.ReadOnly || bound.Access.ReadOnly
	return current, scopes, nil
}

func (s *ScopedPolicy) Check(ctx context.Context, request Request) error {
	p := Identity(ctx)
	if p.TokenHash == "" {
		return s.base.Check(ctx, request)
	}
	if request.Node != s.tokens.node {
		return tokenDenied("token_node_mismatch")
	}
	switch request.Risk {
	case op.RiskRead, op.RiskWrite, op.RiskExec:
	default:
		return tokenDenied("token_risk_denied")
	}
	return s.tokens.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		current, scopes, err := s.tokens.current(ctx, tx, p)
		if err != nil {
			return err
		}
		if err := s.base.Check(WithPrincipal(ctx, current), request); err != nil {
			return err
		}
		if request.Operation == "tools.search" && request.Risk == op.RiskRead && len(request.Resources) == 0 {
			return nil
		}
		if request.Discovery {
			for _, scope := range scopes {
				if !slices.Contains(scope.Risk, request.Risk) {
					continue
				}
				if scope.Node == "*" || scope.Node == s.tokens.node {
					return nil
				}
				if scope.Workspace != "" {
					err := s.tokens.workspace(ctx, tx, scope.Workspace)
					if err == nil {
						return nil
					}
					if errs.Normalize(err).Code != errs.PermissionDenied {
						return err
					}
				}
			}
			return tokenDenied("token_scope_denied")
		}
		matches := func(workspace string) bool {
			for _, scope := range scopes {
				if slices.Contains(scope.Risk, request.Risk) && (scope.Node == "*" || scope.Node == s.tokens.node || workspace != "" && scope.Workspace == workspace) {
					return true
				}
			}
			return false
		}
		if len(request.Resources) == 0 {
			if !matches("") {
				return tokenDenied("token_node_scope_required")
			}
			return nil
		}
		for _, workspace := range request.Resources {
			if err := s.tokens.workspace(ctx, tx, workspace); err != nil {
				return err
			}
			if !matches(workspace) {
				return tokenDenied("token_scope_denied")
			}
		}
		return nil
	})
}

// Metadata 只供已认证入口读取当前有效元数据，不返回key或其哈希。
func (t *Tokens) Metadata(ctx context.Context, bound Principal) (TokenClient, error) {
	var result TokenClient
	err := t.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		p, scopes, err := t.current(ctx, tx, bound)
		if err != nil {
			return err
		}
		result.ID, result.Principal, result.Scopes, result.AgentThread = p.Client, p.ID, scopes, p.AgentThread
		return tx.QueryRowContext(ctx, `SELECT c.label,c.run_profile,t.expires_at FROM authz_client c JOIN authz_token t ON t.client=c.id WHERE t.hash=?`, p.TokenHash).Scan(&result.Label, &result.RunProfile, &result.ExpiresAt)
	})
	return result, err
}

// SessionScopes 返回令牌在指定项目上的有效交集；无项目时只保留显式节点范围。
func (t *Tokens) SessionScopes(ctx context.Context, workspace string) ([]TokenScope, error) {
	var result []TokenScope
	err := t.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		p, scopes, err := t.current(ctx, tx, Identity(ctx))
		if err != nil {
			return err
		}
		if workspace != "" {
			if err := t.workspace(ctx, tx, workspace); err != nil {
				return err
			}
		}
		result, err = t.sessionScopes(p, scopes, workspace)
		return err
	})
	return result, err
}

func (t *Tokens) sessionScopes(p Principal, scopes []TokenScope, workspace string) ([]TokenScope, error) {
	risks := []op.Risk{}
	for _, scope := range scopes {
		if scope.Node != "*" && scope.Node != t.node && (workspace == "" || scope.Workspace != workspace) {
			continue
		}
		for _, risk := range scope.Risk {
			if risk != op.RiskRead && (!p.Access.Owner || p.Access.ReadOnly) {
				continue
			}
			if (risk == op.RiskRead || risk == op.RiskWrite || risk == op.RiskExec) && !slices.Contains(risks, risk) {
				risks = append(risks, risk)
			}
		}
	}
	if len(risks) == 0 {
		return nil, tokenDenied("token_session_scope_denied")
	}
	if workspace != "" {
		return []TokenScope{{Workspace: workspace, Risk: risks}}, nil
	}
	return []TokenScope{{Node: t.node, Risk: risks}}, nil
}
