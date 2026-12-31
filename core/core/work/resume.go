package work

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/obs"
)

// Resume 认领已完成启动对账的计划。调用方授权并核对实时配置后，
// prepare 在事务内校验计划摘要和步骤对应关系，不得执行外部操作。
func (m *Manager) Resume(ctx context.Context, record host.WorkRecord, observe host.AttemptID, prepare func(json.RawMessage, []host.AttemptRecord) (op.Handler, any, error)) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.recovering || m.workers[record.ID] != nil {
		return errs.New(errs.Precondition, "work_busy", "任务正在执行或对账")
	}
	var handler op.Handler
	var args any
	err := m.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		current, err := get(ctx, tx, record.ID)
		if err != nil {
			return err
		}
		if current.Version != record.Version || current.Op != record.Op || current.Name != record.Name ||
			current.Plugin != record.Plugin || current.ProviderRef != record.ProviderRef || current.ConfigVersion != record.ConfigVersion ||
			current.Principal != record.Principal || current.Workspace != record.Workspace {
			return errs.New(errs.Conflict, "work_resume_mismatch", "任务版本、配置或归属已改变")
		}
		if State(current.State) != Unknown || current.EndedAt != nil {
			return errs.New(errs.Precondition, "work_not_resumable", "任务当前状态不允许续跑")
		}
		var plan string
		err = tx.QueryRowContext(ctx, `SELECT plan FROM work_plan WHERE work=? AND (recovered=1 OR ?<>'')`, current.ID, observe).Scan(&plan)
		if err == sql.ErrNoRows {
			return errs.New(errs.Precondition, "work_plan_unavailable", "没有可续跑的中断计划")
		}
		if err != nil {
			return err
		}
		history, err := attempts(ctx, tx, current.ID)
		if err != nil {
			return err
		}
		// 仅允许接回明确指定的最后一次尝试。前缀保持连续成功约束。
		if observe != "" {
			if len(history) == 0 {
				return errs.New(errs.Precondition, "work_attempt_missing", "没有可接回的步骤")
			}
			last := history[len(history)-1]
			if last.ID != observe || last.State != "unknown" || last.Ordinal != len(history) {
				return errs.New(errs.Precondition, "work_attempt_changed", "待确认的步骤已改变")
			}
		}
		for i, a := range history {
			if a.ID == observe {
				continue
			}
			if a.Ordinal != i+1 || a.State != "succeeded" || a.EndedAt == nil || len(a.Result) == 0 {
				return errs.New(errs.Precondition, "work_attempt_unconfirmed", "任务缺少连续成功的步骤记录")
			}
		}
		handler, args, err = prepare(json.RawMessage(plan), history)
		if err != nil {
			return err
		}
		if handler == nil {
			return errs.New(errs.InvalidInput, "invalid_work", "续跑需要处理函数")
		}
		if _, err := tx.ExecContext(ctx, `UPDATE work_plan SET recovered=0 WHERE work=?`, current.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE op_log SET ended_at=NULL,code=NULL,reason=NULL,side_effect=NULL WHERE id=?`, current.Op); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE work SET result=NULL WHERE id=?`, current.ID); err != nil {
			return err
		}
		return m.update(ctx, tx, current, Preparing, nil)
	})
	if err != nil {
		return err
	}
	m.launch(obs.WithParent(ctx, record.Op), record.ID, Spec{Op: record.Op}, handler, args, record.Version+1)
	return nil
}
