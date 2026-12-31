package work

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/store"
)

// Open 返回持久化的未终结任务；调用方不能据此假定 worker 仍在运行。
func (m *Manager) Open(ctx context.Context) ([]host.WorkRecord, error) {
	var records []host.WorkRecord
	err := m.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT id FROM work WHERE ended_at IS NULL ORDER BY created_at,id`)
		if err != nil {
			return err
		}
		var idsList []ids.WorkID
		for rows.Next() {
			var id ids.WorkID
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			idsList = append(idsList, id)
		}
		err = errors.Join(rows.Err(), rows.Close())
		if err != nil {
			return err
		}
		for _, id := range idsList {
			record, err := get(ctx, tx, id)
			if err != nil {
				return err
			}
			record.Attempts, err = attempts(ctx, tx, id)
			if err != nil {
				return err
			}
			records = append(records, record)
		}
		return nil
	})
	return records, err
}

// Recover 将本进程未持有的未终结任务标为 unknown，再通知提供者核对真实外部状态。
// 合法观察由 Core 校验后提交；部分提供者错误不丢弃其已核实的观察。
func (m *Manager) Recover(ctx context.Context, reconcilers map[string]host.Reconciler) error {
	m.mu.Lock()
	busy := len(m.workers) > 0 || m.recovering
	if !busy {
		m.recovering = true
	}
	m.mu.Unlock()
	if busy {
		return errs.New(errs.Precondition, "workers_active", "存在本进程任务，不能执行启动恢复")
	}
	defer func() { m.mu.Lock(); m.recovering = false; m.mu.Unlock() }()
	open, err := m.Open(ctx)
	if err != nil {
		return err
	}
	for _, record := range open {
		err = m.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
			current, err := get(ctx, tx, record.ID)
			if err != nil {
				return err
			}
			if terminal(State(current.State)) {
				return nil
			}
			if _, err := tx.ExecContext(ctx, `UPDATE work_attempt SET state='unknown',ended_at=NULL WHERE work=? AND state IN ('intended','started')`, record.ID); err != nil {
				return err
			}
			// 只有在执行流程中被重启打断的计划可以接回。原本就是 unknown 的任务保留原资格。
			switch State(current.State) {
			case Accepted, Preparing, Running:
				if _, err := tx.ExecContext(ctx, `UPDATE work_plan SET recovered=1 WHERE work=?`, current.ID); err != nil {
					return err
				}
			}
			result := op.Result{Op: current.Op, Err: unknown("reconcile_required")}
			var evidence *host.Evidence
			if State(current.State) == Unknown && len(current.Result) > 0 {
				var previous recoveryResult
				if err := json.Unmarshal(current.Result, &previous); err != nil {
					return err
				}
				result.Data = previous.Data
				evidence = previous.Evidence
				if previous.Err != nil && previous.Err.Code == errs.UnknownOutcome {
					result.Err = previous.Err
				}
			}
			return m.recordRecovered(ctx, tx, current, Unknown, result, evidence)
		})
		if err != nil {
			return err
		}
	}
	open, err = m.Open(ctx)
	if err != nil {
		return err
	}
	// 一个对账上下文只代表一个已持久化主体，避免批次混入其他用户。
	type recoveryGroup struct{ plugin, principal string }
	groups := map[recoveryGroup][]host.WorkRecord{}
	for _, record := range open {
		key := recoveryGroup{record.Plugin, record.Principal}
		groups[key] = append(groups[key], record)
	}

	var failures []error
	for group, records := range groups {
		plugin := group.plugin
		reconciler := reconcilers[plugin]
		if reconciler == nil {
			continue
		}
		allowed := make(map[ids.WorkID]host.WorkRecord, len(records))
		for _, record := range records {
			allowed[record.ID] = record
		}
		principal := authz.Principal{}
		if group.principal != "" {
			var owner bool
			err := m.store.DB().QueryRowContext(ctx, `SELECT is_owner FROM authz_principal WHERE id=?`, group.principal).Scan(&owner)
			if errors.Is(err, sql.ErrNoRows) {
				failures = append(failures, errs.New(errs.Precondition, "reconciliation_principal_missing", "对账任务的原主体已不存在，任务保留unknown").With("principal", group.principal))
				continue
			}
			if err != nil {
				return err
			}
			principal = authz.Principal{ID: group.principal, Access: authz.Access{Owner: owner, ReadOnly: true}}
		}
		observations, providerErr := reconciler.Reconcile(authz.WithPrincipal(ctx, principal), records)
		if providerErr != nil {
			failures = append(failures, fmt.Errorf("reconcile %s: %w", plugin, providerErr))
		}
		if err := validateObservations(observations, allowed); err != nil {
			failures = append(failures, fmt.Errorf("observations %s: %w", plugin, err))
			continue
		}
		commitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		err := m.store.WithTx(commitCtx, func(ctx context.Context, tx *sql.Tx) error {
			for _, observation := range observations {
				expected := allowed[observation.Work]
				current, err := get(ctx, tx, observation.Work)
				if err != nil {
					return err
				}
				if current.Plugin != plugin || current.Op != expected.Op || current.ProviderRef != expected.ProviderRef || current.Version != expected.Version {
					return errs.New(errs.Conflict, "reconciliation_version_conflict", "任务在对账期间已改变")
				}
				if observation.State == host.ObservationUnknown && (observation.Data == nil || observation.Evidence == nil) && len(current.Result) > 0 {
					var previous recoveryResult
					if err := json.Unmarshal(current.Result, &previous); err != nil {
						return err
					}
					if observation.Data == nil {
						observation.Data = previous.Data
					}
					if observation.Evidence == nil {
						observation.Evidence = previous.Evidence
					}
				}
				result := observationResult(current.Op, observation)
				if err := m.recordRecovered(ctx, tx, current, State(observation.State), result, observation.Evidence); err != nil {
					return err
				}
			}
			return nil
		})
		cancel()
		if err != nil {
			failures = append(failures, fmt.Errorf("apply observations %s: %w", plugin, err))
		}
	}
	return errors.Join(failures...)
}

func validateObservations(observations []host.Observation, allowed map[ids.WorkID]host.WorkRecord) error {
	seen := make(map[ids.WorkID]bool, len(observations))
	for _, observation := range observations {
		record, ok := allowed[observation.Work]
		if !ok {
			return errs.New(errs.PermissionDenied, "observation_out_of_scope", "观察报告包含未授予的任务")
		}
		if seen[observation.Work] {
			return errs.New(errs.InvalidInput, "duplicate_observation", "同一批对账重复报告任务")
		}
		seen[observation.Work] = true
		switch observation.State {
		case host.ObservationSucceeded:
			if observation.Err != nil {
				return errs.New(errs.InvalidInput, "observation_error_mismatch", "成功观察不能带错误")
			}
		case host.ObservationFailed:
			if observation.Err == nil {
				return errs.New(errs.InvalidInput, "observation_error_required", "失败观察必须说明错误")
			}
			switch observation.Err.Code {
			case errs.InvalidInput, errs.NotFound, errs.PermissionDenied, errs.Conflict, errs.Precondition, errs.Unavailable, errs.Timeout, errs.Internal:
			default:
				return errs.New(errs.InvalidInput, "observation_error_mismatch", "失败观察的错误码与状态不符")
			}
		case host.ObservationCancelled:
			if observation.Err != nil && observation.Err.Code != errs.Cancelled {
				return errs.New(errs.InvalidInput, "observation_error_mismatch", "取消观察的错误码必须是 cancelled")
			}
		case host.ObservationUnknown:
			if observation.Err != nil && observation.Err.Code != errs.UnknownOutcome {
				return errs.New(errs.InvalidInput, "observation_error_mismatch", "未知观察的错误码必须是 unknown_outcome")
			}
		default:
			return errs.New(errs.InvalidInput, "invalid_observation_state", "恢复尚不支持此观察状态")
		}
		evidence := observation.Evidence
		if observation.State != host.ObservationUnknown && evidence == nil {
			return errs.New(errs.Precondition, "observation_evidence_required", "确定终态必须提供可复查证据")
		}
		if evidence != nil {
			if (evidence.Kind != host.EvidenceResultRecord && evidence.Kind != host.EvidenceProcessExit) || strings.TrimSpace(evidence.Reference) == "" || evidence.ObservedAt.IsZero() || evidence.ObservedAt.Before(record.CreatedAt) {
				return errs.New(errs.InvalidInput, "invalid_observation_evidence", "观察证据需要类型、可复查引用与不早于任务创建的观察时间")
			}
		}
		if _, err := json.Marshal(observation.Data); err != nil {
			return errs.Wrap(err, errs.InvalidInput, "invalid_observation_data", "观察结果无法编码")
		}
	}
	return nil
}

func observationResult(id ids.OpID, observation host.Observation) op.Result {
	result := op.Result{Op: id, Data: observation.Data, Err: observation.Err}
	if result.Err == nil {
		switch observation.State {
		case host.ObservationUnknown:
			result.Err = unknown("observation_unconfirmed")
		case host.ObservationCancelled:
			result.Err = errs.New(errs.Cancelled, "reconciled_cancelled", "任务已确认停止")
			result.Err.SideEffect = errs.SideEffectPossible
		}
	}
	if result.Err != nil {
		copy := *result.Err
		result.Err = &copy
		result.Err.Op = id
	}
	return result
}

// recoveryResult 在原 op.Result 上保存证明与仍未证实的历史尝试，Wait 可忽略这些新增字段。
type recoveryResult struct {
	op.Result
	Evidence           *host.Evidence   `json:"evidence,omitempty"`
	UnresolvedAttempts []host.AttemptID `json:"unresolved_attempts,omitempty"`
}

func (m *Manager) recordRecovered(ctx context.Context, tx *sql.Tx, record host.WorkRecord, state State, result op.Result, evidence *host.Evidence) error {
	if State(record.State) != state {
		if err := Transition(State(record.State), state); err != nil {
			return err
		}
	}
	history, err := attempts(ctx, tx, record.ID)
	if err != nil {
		return err
	}
	var unresolved []host.AttemptID
	for _, attempt := range history {
		if attempt.State == "intended" || attempt.State == "started" || attempt.State == "unknown" {
			unresolved = append(unresolved, attempt.ID)
		}
	}
	raw, err := json.Marshal(recoveryResult{Result: result, Evidence: evidence, UnresolvedAttempts: unresolved})
	if err != nil {
		return err
	}
	now := time.Now().UTC().UnixMilli()
	var ended any
	if terminal(state) {
		ended = now
	}
	var code, reason, side any
	if result.Err != nil {
		code = string(result.Err.Code)
		reason = result.Err.Reason
		side = string(result.Err.SideEffect)
	}
	res, err := tx.ExecContext(ctx, `UPDATE work SET state=?,result=?,code=?,reason=?,side_effect=?,updated_at=?,ended_at=?,version=version+1 WHERE id=? AND version=?`, state, string(raw), code, reason, side, now, ended, record.ID, record.Version)
	if err = store.CheckVersion(res, err); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE op_log SET ended_at=?,code=?,reason=?,side_effect=? WHERE id=?`, now, code, reason, side, record.Op); err != nil {
		return err
	}
	data, err := json.Marshal(struct {
		State              State            `json:"state"`
		Evidence           *host.Evidence   `json:"evidence,omitempty"`
		UnresolvedAttempts []host.AttemptID `json:"unresolved_attempts,omitempty"`
	}{state, evidence, unresolved})
	if err != nil {
		return err
	}
	return m.store.Emit(ctx, event.Event{Type: event.WorkStateChanged, Resource: string(record.ID), Op: record.Op, Data: data})
}
