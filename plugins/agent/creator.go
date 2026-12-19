package agent

import (
	"context"
	"database/sql"
	"errors"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
)

// SessionBinding 是宿主验证后的用户会话归属。
type SessionBinding struct {
	ID        string
	Principal string
	Client    string
	Workspace string
	EndedAt   *int64
}

// SessionResolver 只解析由本次可信调用者拥有的真实用户会话。
type SessionResolver func(context.Context, string) (SessionBinding, error)

// RunBinding 是宿主授权组装层读取的线程归属，不包含凭据。
type RunBinding struct {
	ID, Identity, Work, Workspace, State, CreatorRef string
}

type creatorBinding struct {
	ref string
}

type creatorThread struct {
	id, identity, instance, node, workspace, state string
}

func (m *Module) registrationParent(ctx context.Context, caller host.CallerInfo, workspace string) (string, error) {
	if err := validateCaller(caller); err != nil {
		return "", err
	}
	if caller.AgentThread == "" {
		return "", nil
	}
	parent, err := m.loadCreatorThread(ctx, caller.AgentThread, workspace)
	if err != nil {
		return "", err
	}
	return parent.identity, nil
}

func (m *Module) resolveCreator(ctx context.Context, caller host.CallerInfo, session, identityParent, workspace string) (creatorBinding, error) {
	if err := validateCaller(caller); err != nil {
		return creatorBinding{}, err
	}
	if caller.AgentThread != "" {
		if session != "" {
			return creatorBinding{}, errs.New(errs.InvalidInput, "agent_session_override", "Agent调用不能指定用户Session作为创建者")
		}
		parent, err := m.loadCreatorThread(ctx, caller.AgentThread, workspace)
		if err != nil {
			return creatorBinding{}, err
		}
		if identityParent != "" && identityParent != parent.identity {
			return creatorBinding{}, errs.New(errs.PermissionDenied, "identity_parent_mismatch", "Agent不能启动其他父Agent登记的身份")
		}
		return creatorBinding{ref: parent.id}, nil
	}
	if m.config.SessionResolver == nil {
		return creatorBinding{}, errs.New(errs.Unavailable, "creator_session_unavailable", "可信用户Session解析器尚未装配")
	}
	if session == "" {
		return creatorBinding{}, errs.New(errs.Precondition, "creator_session_required", "普通用户启动Agent需要真实Session")
	}
	if kind, _, err := ids.Parse(session); err != nil || kind != ids.KindSession {
		return creatorBinding{}, errs.New(errs.InvalidInput, "creator_session_invalid", "创建者必须是已登记的 ses_ 用户Session")
	}
	if identityParent != "" {
		return creatorBinding{}, errs.New(errs.PermissionDenied, "identity_parent_required", "该身份只能由登记它的父Agent启动")
	}
	binding, err := m.config.SessionResolver(ctx, session)
	if err != nil {
		return creatorBinding{}, err
	}
	if binding.ID != session || binding.Principal != caller.Principal || binding.Client != caller.Client || binding.Workspace != workspace {
		return creatorBinding{}, errs.New(errs.PermissionDenied, "creator_session_mismatch", "用户Session与当前调用者或Workspace不匹配")
	}
	if binding.EndedAt != nil {
		return creatorBinding{}, errs.New(errs.Precondition, "creator_session_ended", "用户Session已结束")
	}
	return creatorBinding{ref: session}, nil
}

// RunBinding 只读取 Agent 线程表，供宿主授权器核验原运行归属。
func (m *Module) RunBinding(ctx context.Context, thread string) (RunBinding, error) {
	if m.store == nil {
		return RunBinding{}, errs.New(errs.Unavailable, "agent_store_unavailable", "Agent存储尚未装配")
	}
	if kind, _, err := ids.Parse(thread); err != nil || kind != ids.KindThread {
		return RunBinding{}, errs.New(errs.InvalidInput, "agent_thread_invalid", "授权核验需要合法的Agent线程编号")
	}
	var binding RunBinding
	err := m.store.Tx(ctx, func(tx host.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT id,identity,coalesce(work,''),coalesce(workspace,''),state,coalesce(creator_ref,'') FROM p_agent_thread WHERE id=?`, thread).Scan(&binding.ID, &binding.Identity, &binding.Work, &binding.Workspace, &binding.State, &binding.CreatorRef)
	})
	if err != nil {
		return RunBinding{}, recordError(err, "thread")
	}
	return binding, nil
}

func validateCaller(caller host.CallerInfo) error {
	if caller.Principal == "" || caller.Client == "" {
		return errs.New(errs.PermissionDenied, "creator_caller_unavailable", "Agent创建需要已验证的本机用户与客户端")
	}
	return nil
}

func (m *Module) loadCreatorThread(ctx context.Context, id, workspace string) (creatorThread, error) {
	if kind, _, err := ids.Parse(id); err != nil || kind != ids.KindThread {
		return creatorThread{}, errs.New(errs.PermissionDenied, "creator_thread_invalid", "可信Agent调用来源不是合法线程")
	}
	var thread creatorThread
	err := m.store.DB().QueryRowContext(ctx, `SELECT id,identity,instance,node,coalesce(workspace,''),state FROM p_agent_thread WHERE id=?`, id).Scan(&thread.id, &thread.identity, &thread.instance, &thread.node, &thread.workspace, &thread.state)
	if errors.Is(err, sql.ErrNoRows) {
		return creatorThread{}, errs.New(errs.PermissionDenied, "creator_thread_missing", "可信Agent调用来源没有本机线程记录")
	}
	if err != nil {
		return creatorThread{}, storage(err)
	}
	if thread.state == "completing" || thread.state == "ended" || thread.state == "packed" || thread.state == "broken" {
		return creatorThread{}, errs.New(errs.Precondition, "creator_thread_unavailable", "父Agent线程已进入收尾或不可用状态")
	}
	local := false
	for _, instance := range m.config.Instances {
		if instance.ID == thread.instance && instance.Node == thread.node {
			local = true
			break
		}
	}
	if !local {
		return creatorThread{}, errs.New(errs.Precondition, "creator_thread_not_local", "父Agent线程不属于当前本机运行时")
	}
	if thread.workspace == "" || thread.workspace != workspace {
		return creatorThread{}, errs.New(errs.PermissionDenied, "creator_workspace_mismatch", "父Agent与新线程必须属于同一可访问Workspace")
	}
	return thread, nil
}

// saveCreator 与新线程行在同一宿主事务中保存创建者路由。
func saveCreator(ctx context.Context, tx host.Tx, thread, creatorRef string) error {
	kind, _, err := ids.Parse(creatorRef)
	if err != nil || (kind != ids.KindThread && kind != ids.KindSession) {
		return errs.New(errs.InvalidInput, "creator_ref_invalid", "创建者路由必须是合法的Agent线程或用户Session")
	}
	result, err := tx.ExecContext(ctx, `UPDATE p_agent_thread SET creator_ref=? WHERE id=? AND creator_ref IS NULL`, creatorRef, thread)
	if err != nil {
		return storage(err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return storage(err)
	}
	if count != 1 {
		return errs.New(errs.Conflict, "creator_ref_conflict", "线程不存在或创建者路由已经确定")
	}
	return nil
}
