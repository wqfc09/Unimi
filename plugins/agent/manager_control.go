package agent

import (
	"context"
	"database/sql"

	"github.com/wqfc09/unimi/core/contract/errs"
)

// authorizeThreadManager 将可信 Agent 来源限制为目标线程登记的直接创建者。
// allowSelf 只用于 Agent 对自己的线程发出停止请求。
func (m *Module) authorizeThreadManager(ctx context.Context, thread Thread, allowSelf bool) error {
	caller, err := m.h.Caller(ctx)
	if err != nil {
		return err
	}
	if err = validateCaller(caller); err != nil {
		return err
	}
	if caller.AgentThread == "" {
		return nil
	}
	if allowSelf && caller.AgentThread == thread.ID {
		return nil
	}

	var creator sql.NullString
	err = m.store.DB().QueryRowContext(ctx, `SELECT creator_ref FROM p_agent_thread WHERE id=?`, thread.ID).Scan(&creator)
	if err != nil {
		return recordError(err, "thread")
	}
	if !creator.Valid || creator.String == "" || caller.AgentThread != creator.String {
		return errs.New(errs.PermissionDenied, "thread_creator_required", "Agent只能管理由自己直接创建的线程")
	}
	if _, err = m.loadCreatorThread(ctx, caller.AgentThread, thread.Workspace); err != nil {
		return err
	}
	return nil
}

func ensureThreadAcceptsControl(thread Thread) error {
	switch thread.State {
	case "completing", "ended", "packed", "broken":
		return errs.New(errs.Precondition, "thread_unavailable", "当前线程状态不能接收管理操作")
	default:
		return nil
	}
}

func (m *Module) verifyBackgroundClaim(ctx context.Context, thread Thread) error {
	r, err := m.runtimeForThread(ctx, thread)
	if err != nil {
		return err
	}
	if !r.Info().Caps.Turns.BackgroundWork {
		return errs.New(errs.Precondition, "background_claim_unsupported", "运行时没有声明可核验的后台工作认领能力")
	}
	ref, err := m.ref(ctx, thread.ID)
	if err != nil {
		return err
	}
	observed, err := r.Inspect(ctx, ref)
	if err != nil {
		return errs.Wrap(err, errs.Unavailable, "background_state_unavailable", "无法核验运行时后台工作与活动回合状态")
	}
	if !observed.Alive || !observed.BackgroundPending || observed.Turn != nil || observed.State != "waiting" {
		return errs.New(errs.Precondition, "background_state_mismatch", "运行时实际状态与待认领后台工作不一致")
	}
	return nil
}
