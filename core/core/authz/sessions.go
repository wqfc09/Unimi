package authz

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/store"
)

// Sessions 保存本机客户端的会话归属；会话 ID 本身不是凭据。
type Sessions struct {
	state *store.Store
	node  string
}

// NewSessions 绑定本机数据库与节点，未提供网络会话认证。
func NewSessions(state *store.Store, node string) *Sessions {
	return &Sessions{state: state, node: node}
}

// SessionStartInput 中的外部关联只用于区分会话，不授予访问权限。
type SessionStartInput struct {
	Workspace   string `json:"workspace,omitempty"`
	ExternalRef string `json:"external_ref,omitempty"`
}

// SessionEndInput 指定当前用户要结束的会话。
type SessionEndInput struct {
	Session string `json:"session"`
}

// Session 是经过当前用户归属检查的会话记录。
type Session struct {
	ID          string `json:"id"`
	Principal   string `json:"principal"`
	Client      string `json:"client"`
	Workspace   string `json:"workspace,omitempty"`
	ExternalRef string `json:"external_ref,omitempty"`
	StartedAt   int64  `json:"started_at"`
	EndedAt     *int64 `json:"ended_at,omitempty"`
}

// Start 同一客户端、项目与外部关联复用活动会话，结束后再开始生成新会话。
func (s *Sessions) Start(ctx context.Context, in SessionStartInput) (Session, error) {
	p := Identity(ctx)
	if p.ID == "" || p.Client == "" || p.ViaNode != "" {
		return Session{}, errs.New(errs.PermissionDenied, "local_session_required", "当前仅接受已验证本机客户端创建会话")
	}
	var result Session
	err := s.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var owner bool
		var profile string
		err := tx.QueryRowContext(ctx, `SELECT p.is_owner,c.run_profile FROM authz_client c JOIN authz_principal p ON p.id=c.principal WHERE c.id=? AND c.principal=? AND c.revoked_at IS NULL`, p.Client, p.ID).Scan(&owner, &profile)
		if errors.Is(err, sql.ErrNoRows) {
			return errs.New(errs.PermissionDenied, "session_client_unavailable", "会话需要当前有效且属于本人的客户端")
		}
		if err != nil {
			return err
		}
		if profile != "default" && profile != "read_only" {
			return errs.New(errs.Precondition, "session_profile_unsupported", "当前客户端配置档尚未支持会话")
		}
		if in.Workspace != "" {
			var authority, state string
			err := tx.QueryRowContext(ctx, `SELECT authority_node,state FROM res_workspace WHERE id=?`, in.Workspace).Scan(&authority, &state)
			if errors.Is(err, sql.ErrNoRows) {
				return errs.New(errs.NotFound, "workspace_not_found", "工作区尚未登记")
			}
			if err != nil {
				return err
			}
			if authority != s.node || state != "active" {
				return errs.New(errs.Precondition, "local_workspace_required", "当前会话只支持本机活动工作区")
			}
		}
		var tokenScopes []TokenScope
		if p.TokenHash != "" {
			tokenScopes, err = NewTokens(s.state, s.node).SessionScopes(ctx, in.Workspace)
			if err != nil {
				return err
			}
		}
		var previousScopes string
		err = tx.QueryRowContext(ctx, `SELECT id,started_at,scopes FROM authz_session WHERE principal=? AND client=? AND COALESCE(workspace,'')=? AND COALESCE(external_ref,'')=? AND ended_at IS NULL ORDER BY started_at,id LIMIT 1`, p.ID, p.Client, in.Workspace, in.ExternalRef).Scan(&result.ID, &result.StartedAt, &previousScopes)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		result.Principal, result.Client, result.Workspace, result.ExternalRef = p.ID, p.Client, in.Workspace, in.ExternalRef
		if err == nil {
			if p.TokenHash != "" {
				var previous []TokenScope
				if err := json.Unmarshal([]byte(previousScopes), &previous); err != nil {
					return errs.Wrap(err, errs.Unavailable, "session_scopes_invalid", "会话范围记录无效")
				}
				// SessionScopes 已收敛到本次具体项目或本机；复用会话只可收窄。
				current := tokenScopes[0]
				risks := []op.Risk{}
				for _, original := range previous {
					if original.Workspace != current.Workspace || original.Node != current.Node {
						continue
					}
					for _, risk := range current.Risk {
						if slices.Contains(original.Risk, risk) && !slices.Contains(risks, risk) {
							risks = append(risks, risk)
						}
					}
				}
				if len(risks) == 0 {
					return tokenDenied("session_scope_denied")
				}
				current.Risk = risks
				encoded, err := json.Marshal([]TokenScope{current})
				if err != nil {
					return err
				}
				_, err = tx.ExecContext(ctx, `UPDATE authz_session SET scopes=? WHERE id=?`, string(encoded), result.ID)
				return err
			}
			return nil
		}
		result.ID, result.StartedAt = string(ids.NewSession()), time.Now().UTC().UnixMilli()
		allow := []string{"read"}
		if owner && profile == "default" && !p.Access.ReadOnly {
			allow = append(allow, "write", "exec")
		}
		scope, err := json.Marshal([]map[string]any{{"workspace": in.Workspace, "risk": allow}})
		if p.TokenHash != "" {
			scope, err = json.Marshal(tokenScopes)
		}
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO authz_session(id,principal,client,workspace,scopes,external_ref,started_at) VALUES(?,?,?,?,?,?,?)`, result.ID, p.ID, p.Client, nullable(in.Workspace), string(scope), nullable(in.ExternalRef), result.StartedAt)
		return err
	})
	return result, err
}

// Resolve 只返回当前用户的会话；结束后的记录仍可作为历史归属依据。
func (s *Sessions) Resolve(ctx context.Context, id string) (Session, error) {
	p := Identity(ctx)
	if p.ID == "" || p.ViaNode != "" {
		return Session{}, errs.New(errs.PermissionDenied, "local_session_required", "当前仅支持已验证本机用户查询会话")
	}
	if kind, _, err := ids.Parse(id); err != nil || kind != ids.KindSession {
		return Session{}, errs.New(errs.Precondition, "session_kind_unavailable", "当前只支持已登记 ses_ 会话；Agent线程关系尚未接入")
	}
	var result Session
	err := s.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `SELECT id,principal,client,COALESCE(workspace,''),COALESCE(external_ref,''),started_at,ended_at FROM authz_session WHERE id=? AND principal=?`, id, p.ID).Scan(&result.ID, &result.Principal, &result.Client, &result.Workspace, &result.ExternalRef, &result.StartedAt, &result.EndedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return errs.New(errs.NotFound, "session_not_found", "当前用户没有该会话")
		}
		if err == nil && p.TokenHash != "" {
			if result.Client != p.Client {
				return tokenDenied("session_client_required")
			}
			if _, err := NewTokens(s.state, s.node).SessionScopes(ctx, result.Workspace); err != nil {
				return err
			}
		}
		return err
	})
	return result, err
}

// End 幂等记录结束时间，保留本人历史计划与笔记的归属。
func (s *Sessions) End(ctx context.Context, id string) (Session, error) {
	if _, err := s.Resolve(ctx, id); err != nil {
		return Session{}, err
	}
	if _, err := s.state.DB().ExecContext(ctx, `UPDATE authz_session SET ended_at=COALESCE(ended_at,?) WHERE id=? AND principal=?`, time.Now().UTC().UnixMilli(), id, Identity(ctx).ID); err != nil {
		return Session{}, err
	}
	return s.Resolve(ctx, id)
}

// Definitions 提供当前本机客户端的会话开始与结束操作。
func (s *Sessions) Definitions() []op.Def {
	return []op.Def{
		{Name: "session.start", Summary: "创建或恢复本机客户端的活动会话", Risk: op.RiskRead, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisAlways, Input: SessionStartInput{}, Handler: func(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
			result, err := s.Start(ctx, args.(SessionStartInput))
			if err != nil {
				return nil, err
			}
			return map[string]any{"session": result, "brief": map[string]string{"node": s.node, "workspace": result.Workspace}}, nil
		}},
		{Name: "session.end", Summary: "结束本机客户端会话并保留历史归属", Risk: op.RiskWrite, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Input: SessionEndInput{}, Handler: func(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
			return s.End(ctx, args.(SessionEndInput).Session)
		}},
	}
}
