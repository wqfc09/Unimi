package app

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/store"
	"github.com/wqfc09/unimi/plugins/agent"
	agentenv "github.com/wqfc09/unimi/plugins/runtime-agent-env"
)

// agentMCPCallbacks 只交给可信环境组装组件，不发布为客户端签发入口。
func agentMCPCallbacks(state *store.Store, tokens *authz.Tokens, agents *agent.Module, sessions *authz.Sessions, node string, address func() string) (agentenv.MCPIssuer, agentenv.MCPRevoker) {
	issuer := authz.NewAgentTokenIssuer(tokens, func(ctx context.Context, grant authz.AgentRunAuthorization) error {
		binding, err := agents.RunBinding(ctx, grant.Thread)
		if err != nil {
			return err
		}
		if binding.Work == "" || binding.Workspace != grant.Workspace || (binding.State != "starting" && binding.State != "idle" && binding.State != "running" && binding.State != "waiting") {
			return errs.New(errs.PermissionDenied, "agent_run_unavailable", "线程尚未获准执行或已进入收尾")
		}
		return state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
			var principal, client, workspace string
			err := tx.QueryRowContext(ctx, `SELECT coalesce(w.principal,''),coalesce(o.client,''),coalesce(w.workspace,'') FROM work w JOIN op_log o ON o.id=w.op WHERE w.id=? AND w.plugin='agent' AND w.ended_at IS NULL`, binding.Work).Scan(&principal, &client, &workspace)
			if errors.Is(err, sql.ErrNoRows) {
				return errs.New(errs.PermissionDenied, "agent_start_work_unavailable", "线程没有有效的原启动任务")
			}
			if err != nil {
				return err
			}
			if principal != grant.Principal || client != grant.Client || workspace != grant.Workspace {
				return errs.New(errs.PermissionDenied, "agent_start_caller_mismatch", "凭据请求与原启动用户、客户端或工作区不符")
			}
			caller := authz.Identity(ctx)
			if caller.AgentThread != "" {
				if binding.CreatorRef != caller.AgentThread {
					return errs.New(errs.PermissionDenied, "agent_creator_mismatch", "当前Agent不是该线程的创建者")
				}
				return nil
			}
			session, err := sessions.Resolve(ctx, binding.CreatorRef)
			if err != nil {
				return err
			}
			if session.Workspace != grant.Workspace || session.Client != grant.Client || session.EndedAt != nil {
				return errs.New(errs.PermissionDenied, "agent_creator_session_unavailable", "创建者Session已结束或工作区不符")
			}
			return nil
		})
	})
	issue := func(ctx context.Context, request agentenv.MCPRequest) (agentenv.MCPGrant, error) {
		if request.Node != node || len(request.Workspaces) != 1 {
			return agentenv.MCPGrant{}, errs.New(errs.Precondition, "agent_mcp_scope_unsupported", "线程MCP当前需要本机单工作区")
		}
		binding, err := agents.RunBinding(ctx, request.Run)
		if err != nil {
			return agentenv.MCPGrant{}, err
		}
		if binding.Identity != request.Identity {
			return agentenv.MCPGrant{}, errs.New(errs.PermissionDenied, "agent_identity_mismatch", "环境身份与持久线程不符")
		}
		endpoint := address()
		u, err := url.Parse(endpoint)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Path != "/mcp" || u.RawQuery != "" || u.Fragment != "" {
			return agentenv.MCPGrant{}, errs.New(errs.Unavailable, "agent_mcp_listener_unavailable", "线程MCP尚未绑定真实监听入口")
		}
		issued, err := issuer.Issue(ctx, authz.AgentTokenOptions{Thread: request.Run, Workspace: request.Workspaces[0], ExpiresAt: time.Now().Add(time.Hour)})
		if err != nil {
			return agentenv.MCPGrant{}, err
		}
		return agentenv.MCPGrant{URL: endpoint, AuthorizationHeader: "Bearer " + issued.Key}, nil
	}
	revoke := func(ctx context.Context, thread string) error {
		if kind, _, err := ids.Parse(thread); err != nil || kind != ids.KindThread {
			return errs.New(errs.InvalidInput, "agent_thread_required", "撤销必须指定线程")
		}
		return state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
			now := time.Now().UnixMilli()
			if _, err := tx.ExecContext(ctx, `UPDATE authz_token SET revoked_at=coalesce(revoked_at,?) WHERE client IN (SELECT id FROM authz_client WHERE agent_thread=?)`, now, thread); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `UPDATE authz_client SET revoked_at=coalesce(revoked_at,?) WHERE agent_thread=?`, now, thread)
			return err
		})
	}
	return issue, revoke
}

// agentRunCheck 从线程逐级追溯创建会话，复核启动任务和原客户端仍然有效。
func agentRunCheck(state *store.Store, node string) func(context.Context, authz.Request) error {
	return func(ctx context.Context, req authz.Request) error {
		p := authz.Identity(ctx)
		return state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
			var workspace string
			err := tx.QueryRowContext(ctx, `WITH RECURSIVE lineage(thread,workspace) AS (
				SELECT id, workspace FROM p_agent_thread WHERE id=?
				UNION
				SELECT t.creator_ref,l.workspace FROM lineage l
				JOIN p_agent_thread t ON t.id=l.thread AND t.workspace=l.workspace AND t.node=?
				JOIN work w ON w.id=t.work AND w.workspace=t.workspace AND w.principal=? AND w.plugin='agent'
				JOIN op_log o ON o.id=w.op AND o.principal=w.principal AND o.node=t.node
				JOIN authz_client c ON c.id=o.client AND c.principal=w.principal AND c.revoked_at IS NULL
				WHERE t.state IN ('starting','idle','running','waiting') AND w.state='running' AND w.ended_at IS NULL
				  AND (c.agent_thread=t.creator_ref OR EXISTS (
					SELECT 1 FROM authz_session s WHERE s.id=t.creator_ref AND s.client=c.id
					  AND s.principal=w.principal AND s.workspace=l.workspace AND s.ended_at IS NULL))
			) SELECT workspace FROM lineage WHERE thread GLOB 'ses_*'`, p.AgentThread, node, p.ID).Scan(&workspace)
			if errors.Is(err, sql.ErrNoRows) {
				return errs.New(errs.PermissionDenied, "agent_run_unavailable", "线程或创建会话已失效")
			}
			if err != nil {
				return err
			}
			for _, resource := range req.Resources {
				if resource != workspace {
					return errs.New(errs.PermissionDenied, "agent_workspace_mismatch", "协作操作超出线程工作区")
				}
			}
			return nil
		})
	}
}
