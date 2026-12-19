package agent

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/roles/runtime"
)

// Reconcile 只重新观察原线程；进程存活时重订阅，死亡时调用 Resume，绝不重新 Start。
func (m *Module) Reconcile(ctx context.Context, open []host.WorkRecord) ([]host.Observation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	completions, err := m.reconcileCompletions(ctx, open)
	if err != nil {
		return nil, err
	}
	allowed := make(map[string]host.WorkRecord, len(open))
	for _, work := range open {
		if work.Name == "agent.thread.complete" {
			continue
		}
		allowed[string(work.ID)] = work
	}
	if len(allowed) == 0 {
		return completions, nil
	}
	rows, err := m.store.DB().QueryContext(ctx, `SELECT id,coalesce(work,''),state FROM p_agent_thread ORDER BY started_at,id`)
	if err != nil {
		return nil, storage(err)
	}
	type entry struct{ id, work, state string }
	var entries []entry
	for rows.Next() {
		var e entry
		if err = rows.Scan(&e.id, &e.work, &e.state); err != nil {
			rows.Close()
			return nil, storage(err)
		}
		entries = append(entries, e)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, storage(err)
	}
	out := completions
	var failures []error
	for _, e := range entries {
		work, ok := allowed[e.work]
		if !ok {
			continue
		}
		if e.state == "ended" || e.state == "packed" || e.state == "broken" {
			observation := host.Observation{Work: work.ID, State: host.ObservationUnknown, Data: map[string]string{"thread": e.id}}
			var completed int64
			if err := m.store.DB().QueryRowContext(ctx, `SELECT count(*) FROM p_agent_completion c JOIN p_agent_thread t ON t.id=c.thread WHERE c.thread=? AND c.cleaned_at=t.completed_at AND c.note IS NOT NULL AND c.note!=''`, e.id).Scan(&completed); err != nil {
				return nil, storage(err)
			}
			if completed == 1 {
				thread, err := m.get(ctx, e.id, true)
				if err != nil {
					return nil, err
				}
				observation.State, observation.Data = host.ObservationSucceeded, thread
				observation.Evidence = &host.Evidence{Kind: host.EvidenceResultRecord, Reference: "agent-completion:" + e.id, ObservedAt: time.Now().UTC()}
			}
			out = append(out, observation)
			continue
		}
		if e.state == "completing" {
			out = append(out, host.Observation{Work: work.ID, State: host.ObservationUnknown, Data: map[string]any{"thread": e.id}, Err: errs.New(errs.UnknownOutcome, "agent_cleanup_pending", "Agent正在收尾，需核对资源释放，不能恢复执行")})
			continue
		}
		recoverErr := m.recover(ctx, e.id)
		if recoverErr != nil {
			m.watchErr[e.id] = recoverErr
			failures = append(failures, recoverErr)
		}
		observation := host.Observation{Work: work.ID, State: host.ObservationUnknown, Data: map[string]any{"thread": e.id}}
		if recoverErr != nil {
			observation.Err = errs.Normalize(recoverErr)
		}
		out = append(out, observation)
	}
	return out, errors.Join(failures...)
}
func (m *Module) recover(ctx context.Context, id string) error {
	t, err := m.get(ctx, id, false)
	if err != nil {
		return err
	}
	var recoveryState, recoveryReason string
	if err := m.store.DB().QueryRowContext(ctx, `SELECT coalesce(replica_recovery_state,''),coalesce(replica_recovery_reason,'') FROM p_agent_thread WHERE id=?`, id).Scan(&recoveryState, &recoveryReason); err != nil {
		return storage(err)
	}
	if recoveryState == "blocked" {
		return errs.New(errs.Conflict, "replica_recovery_blocked", "Replica 绑定需要显式对账后才能继续恢复").With("reason", recoveryReason)
	}
	blockRecovery := func(cause error) error {
		normalized := errs.Normalize(cause)
		reason := "unknown"
		if normalized != nil && normalized.Reason != "" {
			reason = normalized.Reason
		}
		result, updateErr := m.store.DB().ExecContext(ctx, `UPDATE p_agent_thread SET replica_recovery_state='blocked',replica_recovery_reason=?,version=version+1 WHERE id=? AND state NOT IN ('ended','packed','broken')`, reason, id)
		if updateErr != nil {
			return storage(updateErr)
		}
		if rows, rowsErr := result.RowsAffected(); rowsErr != nil || rows != 1 {
			if rowsErr != nil {
				return storage(rowsErr)
			}
			return errs.New(errs.UnknownOutcome, "replica_recovery_blocked", "Replica 对账阻塞状态尚未持久确认")
		}
		return cause
	}
	ref, err := m.ref(ctx, id)
	if err != nil {
		return err
	}
	if ref.Instance == "" || ref.ID == "" || ref.NativeID == "" {
		binding, _, _, bindingErr := m.completionBinding(ctx, id)
		if bindingErr != nil {
			return bindingErr
		}
		if binding.Replica.ID == "" && binding.StartWork != "" && m.config.ReplicaRecoveryBinding != nil {
			recovered, resolveErr := m.config.ReplicaRecoveryBinding(ctx, binding.StartWork, binding.Workspace, binding.Thread)
			if recovered.ID != "" {
				leaseRequired := recovered.State != "released"
				if recovered.Baseline == "" || recovered.Owner != binding.Thread || recovered.State == "" || (leaseRequired && recovered.Lease == "") {
					return blockRecovery(errs.New(errs.UnknownOutcome, "agent_replica_binding_invalid", "从原始启动任务恢复的 Replica 绑定不完整或 owner 不一致"))
				}
				result, updateErr := m.store.DB().ExecContext(ctx, `UPDATE p_agent_thread SET replica_id=?,replica_baseline=?,replica_owner=?,replica_lease=?,version=version+1 WHERE id=? AND state NOT IN ('ended','packed','broken') AND (replica_id IS NULL OR replica_id='')`, recovered.ID, recovered.Baseline, recovered.Owner, recovered.Lease, id)
				if updateErr != nil {
					return storage(updateErr)
				}
				if rows, rowsErr := result.RowsAffected(); rowsErr != nil || rows != 1 {
					if rowsErr != nil {
						return storage(rowsErr)
					}
					return errs.New(errs.UnknownOutcome, "agent_replica_binding_pending", "恢复出的 Replica 绑定尚未持久确认")
				}
				binding.Replica = recovered
			}
			// A provider may return an opaque, owner-matched partial binding with
			// an error (for example a Core mirror split). Persist that evidence
			// before surfacing the error so a later recovery can retry the trusted
			// finalizer instead of losing the only Replica reference.
			if resolveErr != nil {
				if recovered.ID == "" {
					reason := errs.Normalize(resolveErr)
					if reason != nil && (reason.Reason == "replica_work_binding_ambiguous" || reason.Reason == "replica_binding_provider_mismatch" || reason.Reason == "replica_binding_invalid") {
						return blockRecovery(resolveErr)
					}
				}
				return resolveErr
			}
		}
		if binding.Replica.ID != "" && m.config.ReplicaRecovery != nil {
			if err := m.config.ReplicaRecovery(ctx, binding); err != nil {
				return err
			}
			result, updateErr := m.store.DB().ExecContext(ctx, `UPDATE p_agent_thread SET state='broken',version=version+1 WHERE id=? AND state NOT IN ('ended','packed')`, id)
			if updateErr != nil {
				return storage(updateErr)
			}
			if rows, rowsErr := result.RowsAffected(); rowsErr != nil || rows != 1 {
				if rowsErr != nil {
					return storage(rowsErr)
				}
				return errs.New(errs.UnknownOutcome, "agent_replica_recovery_pending", "Replica 已清理但线程状态尚未确认")
			}
			return nil
		}
		return errs.New(errs.UnknownOutcome, "agent_start_pending", "原线程启动引用尚未确认，禁止重发准备、启动或恢复")
	}
	r, err := m.runtimeForThread(ctx, t)
	if err != nil {
		return err
	}
	observed, err := r.Inspect(ctx, ref)
	if err != nil {
		return err
	}
	if !observed.Alive {
		resumed, resumeErr := r.ResumeThread(ctx, ref)
		if resumeErr != nil {
			if _, err = m.store.DB().ExecContext(ctx, `UPDATE p_agent_thread SET state='broken',version=version+1 WHERE id=?`, id); err != nil {
				return storage(err)
			}
			return resumeErr
		}
		if resumed.Instance == "" || resumed.ID == "" || resumed.NativeID == "" {
			return errs.New(errs.UnknownOutcome, "resume_reference_invalid", "恢复返回的运行时引用不完整")
		}
		if _, err = m.store.DB().ExecContext(ctx, `UPDATE p_agent_thread SET runtime_instance=?,runtime_id=?,native_id=?,runtime_cursor='',version=version+1 WHERE id=?`, resumed.Instance, resumed.ID, resumed.NativeID, id); err != nil {
			return storage(err)
		}
		ref = resumed
		if !r.Info().Caps.Approvals.SurviveRestart {
			if _, err = m.store.DB().ExecContext(ctx, `UPDATE p_agent_request SET state='not_resumable' WHERE thread=? AND state='open'`, id); err != nil {
				return storage(err)
			}
		}
		observed, err = r.Inspect(ctx, ref)
		if err != nil {
			return err
		}
	}
	if !observed.Alive {
		return errs.New(errs.Unavailable, "thread_not_alive", "恢复后尚未确认线程存活")
	}
	// 调用 StartTurn 后、保存返回引用前崩溃时，只用 Inspect 的实际活动回合补齐唯一未绑定意图。
	if observed.Turn != nil {
		if observed.Turn.Thread != ref {
			return errs.New(errs.Precondition, "inspect_thread_mismatch", "实际回合属于不同线程")
		}
		var unresolved sql.NullString
		var count int
		if err = m.store.DB().QueryRowContext(ctx, `SELECT min(id),count(*) FROM p_agent_turn WHERE thread=? AND runtime_id IS NULL AND state IN ('starting','unknown','interrupt_requested')`, id).Scan(&unresolved, &count); err != nil {
			return storage(err)
		}
		if count == 1 && observed.Turn.ID != "" && observed.Turn.NativeID != "" {
			if _, err = m.store.DB().ExecContext(ctx, `UPDATE p_agent_turn SET runtime_id=?,native_id=? WHERE id=?`, observed.Turn.ID, observed.Turn.NativeID, unresolved.String); err != nil {
				return storage(err)
			}
		}
	}
	// ReadThread 不含开放请求、失败与用量，只用于核验引用；统一事件续订负责恢复完整投影。
	if r.Info().Caps.Threads.Read {
		snapshot, readErr := r.ReadThread(ctx, ref)
		if readErr != nil {
			return readErr
		}
		if snapshot.Thread != ref {
			return errs.New(errs.Precondition, "snapshot_thread_mismatch", "运行时历史属于不同线程")
		}
		if err = m.reconcileHistory(ctx, id, ref, snapshot); err != nil {
			return err
		}
	}
	// 无 Read 能力或历史无法唯一关联时，未绑定启动意图保持未知，恢复只续订事件。
	if _, err = m.store.DB().ExecContext(ctx, `UPDATE p_agent_turn SET state='unknown' WHERE thread=? AND runtime_id IS NULL AND state='starting'`, id); err != nil {
		return storage(err)
	}
	state := observed.State
	if state != "idle" && state != "running" && state != "waiting" && state != "ended" && state != "broken" {
		return errs.New(errs.Precondition, "inspect_state_unknown", "运行时没有可识别的实际线程状态")
	}
	if state == "ended" {
		state = "broken"
	}
	if _, err = m.store.DB().ExecContext(ctx, `UPDATE p_agent_thread SET state=?,background_pending=?,version=version+1 WHERE id=?`, state, observed.BackgroundPending, id); err != nil {
		return storage(err)
	}
	if err = m.watch(ctx, id, r); err != nil {
		return err
	}
	// started 事件与中断命令之间崩溃时，停止意图仍然有效；只重发停止，不重发回合。
	if active, tr, activeErr := m.active(ctx, id); activeErr == nil && active.State == "interrupt_requested" {
		var started sql.NullInt64
		if err = m.store.DB().QueryRowContext(ctx, `SELECT started_at FROM p_agent_turn WHERE id=?`, active.Turn).Scan(&started); err != nil {
			return storage(err)
		}
		if started.Valid {
			if interruptErr := r.InterruptTurn(ctx, tr); interruptErr != nil {
				return interruptErr
			}
		}
	} else if activeErr != nil && !errors.Is(activeErr, sql.ErrNoRows) {
		return storage(activeErr)
	}
	return m.schedule(ctx, id, r)
}
func (m *Module) reconcileHistory(ctx context.Context, id string, ref runtime.ThreadRef, snapshot runtime.ThreadSnapshot) error {
	// 统一事件重放负责写入缺失终态、项、审批和用量。Read 仅核验已知引用，防止把 SDK 原生 ID 当桥接 ID。
	// 完成得很快的回合可能在保存 StartTurn 返回值前就结束。
	// 只在一个未绑定意图对应一个未登记历史回合时补齐引用，其他情况保持未知。
	var pending []string
	rows, err := m.store.DB().QueryContext(ctx, `SELECT id FROM p_agent_turn WHERE thread=? AND runtime_id IS NULL AND state IN ('starting','unknown','interrupt_requested')`, id)
	if err != nil {
		return storage(err)
	}
	for rows.Next() {
		var value string
		if err = rows.Scan(&value); err != nil {
			rows.Close()
			return storage(err)
		}
		pending = append(pending, value)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return storage(err)
	}
	var unmatched []runtime.TurnRef
	for _, candidate := range snapshot.Turns {
		var known int
		if err = m.store.DB().QueryRowContext(ctx, `SELECT count(*) FROM p_agent_turn WHERE thread=? AND runtime_id=?`, id, candidate.Turn.ID).Scan(&known); err != nil {
			return storage(err)
		}
		if known == 0 {
			unmatched = append(unmatched, candidate.Turn)
		}
	}
	if len(pending) == 1 && len(unmatched) == 1 {
		tr := unmatched[0]
		if tr.Thread != ref {
			return errs.New(errs.Precondition, "snapshot_turn_mismatch", "历史回合的线程引用不匹配")
		}
		if _, err = m.store.DB().ExecContext(ctx, `UPDATE p_agent_turn SET runtime_id=?,native_id=? WHERE id=?`, tr.ID, tr.NativeID, pending[0]); err != nil {
			return storage(err)
		}
	}
	for _, turn := range snapshot.Turns {
		if turn.Turn.Thread != ref {
			return errs.New(errs.Precondition, "snapshot_turn_mismatch", "历史回合的线程引用不匹配")
		}
		var native string
		err := m.store.DB().QueryRowContext(ctx, `SELECT native_id FROM p_agent_turn WHERE thread=? AND runtime_id=?`, id, turn.Turn.ID).Scan(&native)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return storage(err)
		}
		if native != turn.Turn.NativeID {
			return errs.New(errs.Precondition, "snapshot_native_mismatch", "历史回合原生引用发生变化")
		}
	}
	return nil
}
