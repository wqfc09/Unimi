package work

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/obs"
	"github.com/wqfc09/unimi/core/core/store"
)

// Spec 由已完成授权与审计的流水线构造，不接收未经检查的入口参数。
type Spec struct {
	Op                                              ids.OpID
	Name, Plugin, Principal, Workspace, ProviderRef string
	ConfigVersion                                   int64
	IdempotencyKey                                  string
	// Plan 只写入独立计划表，不能进入通用任务记录。
	Plan json.RawMessage `json:"-"`
	// OnDone 在最终结果持久化后调用，适合写入操作结束索引。
	OnDone func(context.Context, op.Result) error
	// OnReplay 在幂等仲裁后、读取原任务缓存前验证持久归属。
	OnReplay func(context.Context, ids.OpID) error
}

// Manager 的运行表只保存本进程实际启动的 worker，数据库是任务事实来源。
type Manager struct {
	store      *store.Store
	mu         sync.Mutex
	workers    map[ids.WorkID]*worker
	keys       map[key]*flight
	recovering bool
}

type worker struct {
	handle *Handle
	done   chan struct{}
	err    error
}
type key struct{ principal, value string }
type flight struct {
	op   ids.OpID
	done chan struct{}
}

// New 创建管理器，不自动恢复或启动数据库中的旧任务。
func New(s *store.Store) *Manager {
	return &Manager{store: s, workers: map[ids.WorkID]*worker{}, keys: map[key]*flight{}}
}

// Start 持久化 accepted 后启动唯一 worker；重复幂等键返回第一次结果。
func (m *Manager) Start(ctx context.Context, spec Spec, handler op.Handler, args any) op.Result {
	if spec.Op == "" || spec.Name == "" || spec.Plugin == "" || handler == nil {
		return op.Result{Op: spec.Op, Err: errs.New(errs.InvalidInput, "invalid_work", "长任务需要操作、插件与处理函数")}
	}
	execute := func() op.Result { return m.start(ctx, spec, handler, args) }
	if spec.IdempotencyKey != "" {
		return m.Idempotent(ctx, spec.Principal, spec.IdempotencyKey, spec.Name, spec.Op, spec.OnReplay, execute)
	}
	return execute()
}

func (m *Manager) start(ctx context.Context, spec Spec, handler op.Handler, args any) op.Result {
	m.mu.Lock()
	if m.recovering {
		m.mu.Unlock()
		return op.Result{Op: spec.Op, Err: errs.New(errs.Precondition, "work_recovering", "启动对账尚未完成")}
	}
	id := ids.NewWork()
	now := time.Now().UTC()
	err := m.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO work(id,op,name,plugin,provider_ref,config_version,principal,workspace,state,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)`, id, spec.Op, spec.Name, spec.Plugin, spec.ProviderRef, spec.ConfigVersion, spec.Principal, spec.Workspace, Accepted, now.UnixMilli(), now.UnixMilli()); err != nil {
			return err
		}
		if len(spec.Plan) != 0 {
			if _, err := tx.ExecContext(ctx, `INSERT INTO work_plan(work,plan) VALUES(?,?)`, id, string(spec.Plan)); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE op_log SET work=? WHERE id=?`, id, spec.Op); err != nil {
			return err
		}
		return m.emit(ctx, id, spec.Op, Accepted)
	})
	if err != nil {
		m.mu.Unlock()
		return op.Result{Op: spec.Op, Err: errs.Normalize(err)}
	}
	m.launch(ctx, id, spec, handler, args, 1)
	m.mu.Unlock()
	return op.Result{Op: spec.Op, Data: op.WorkResult{Work: id}}
}

// launch 在持有管理器锁时登记并启动唯一执行者。
func (m *Manager) launch(ctx context.Context, id ids.WorkID, spec Spec, handler op.Handler, args any, version int64) {
	execution, cancel := context.WithCancel(context.WithoutCancel(ctx))
	h := &Handle{manager: m, id: id, op: spec.Op, ctx: execution, cancel: cancel, cancelled: make(chan struct{})}
	resumed := version > 1
	if resumed || len(spec.Plan) != 0 {
		h.version.Store(version)
	}
	w := &worker{handle: h, done: make(chan struct{})}
	m.workers[id] = w
	go m.run(execution, w, spec, handler, args, resumed)
}

func (m *Manager) run(ctx context.Context, w *worker, spec Spec, handler op.Handler, args any, resumed bool) {
	defer func() { w.handle.cancel(); m.mu.Lock(); delete(m.workers, w.handle.id); close(w.done); m.mu.Unlock() }()
	var data any
	var callErr error
	beginCtx, beginCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer beginCancel()
	beginErr := m.store.WithTx(beginCtx, func(ctx context.Context, tx *sql.Tx) error {
		record, err := get(ctx, tx, w.handle.id)
		if err != nil {
			return err
		}
		if err := w.handle.checkVersion(record); err != nil {
			return err
		}
		if State(record.State) == CancelRequested {
			return errs.New(errs.Cancelled, "cancelled_before_start", "任务在执行前已取消")
		}
		return m.update(ctx, tx, record, Running, nil)
	})
	if beginErr == nil {
		if w.handle.version.Load() != 0 {
			w.handle.version.Add(1)
		}
		func() {
			defer func() {
				if value := recover(); value != nil {
					callErr = errs.Wrap(fmt.Errorf("handler panic: %v", value), errs.Internal, "handler_panic", "插件执行异常")
					callErr.(*errs.Error).SideEffect = errs.SideEffectPossible
				}
			}()
			data, callErr = handler(ctx, args, w.handle)
		}()
	} else {
		callErr = beginErr
	}
	_, contractError := callErr.(*errs.Error)
	if !contractError && errors.Is(callErr, context.Canceled) && ctx.Err() != nil {
		callErr = errs.New(errs.Cancelled, "work_cancelled", "任务已确认停止")
	}
	if failure := w.handle.failure(); failure != nil {
		callErr = errs.Wrap(failure, errs.UnknownOutcome, "work_progress_not_recorded", "任务记录写入失败，请核对原任务")
		callErr.(*errs.Error).SideEffect = errs.SideEffectPossible
	}
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	result, persistErr := m.complete(finish, w.handle.id, data, callErr, resumed, w.handle)
	if persistErr != nil {
		w.err = persistErr
		result = op.Result{Op: spec.Op, Err: unknown("work_result_not_recorded")}
		result.Err.Cause = persistErr
		obs.Log(ctx).ErrorContext(ctx, "work.finish_failed", "work", w.handle.id, "error", persistErr)
	}
	if spec.OnDone != nil && (persistErr == nil || errs.Normalize(persistErr).Reason != "work_fenced") {
		if err := spec.OnDone(finish, result); err != nil {
			w.err = errors.Join(w.err, err)
			obs.Log(ctx).ErrorContext(ctx, "work.on_done_failed", "work", w.handle.id, "error", err)
		}
	}

}

// Get 读取长任务与其副作用尝试。
func (m *Manager) Get(ctx context.Context, id ids.WorkID) (host.WorkRecord, error) {
	var record host.WorkRecord
	err := m.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		record, err = get(ctx, tx, id)
		if err != nil {
			return err
		}
		record.Attempts, err = attempts(ctx, tx, id)
		return err
	})
	return record, err
}

// Wait 等待本进程 worker 收尾；旧任务直接返回数据库中的当前结果，不重新执行。
func (m *Manager) Wait(ctx context.Context, id ids.WorkID) (op.Result, error) {
	m.mu.Lock()
	w := m.workers[id]
	m.mu.Unlock()
	if w != nil {
		select {
		case <-w.done:
			if w.err != nil {
				return op.Result{}, w.err
			}
		case <-ctx.Done():
			return op.Result{}, ctx.Err()
		}
	}
	record, err := m.Get(ctx, id)
	if err != nil {
		return op.Result{}, err
	}
	if len(record.Result) == 0 {
		return op.Result{Op: record.Op, Err: unknown("work_not_terminal")}, nil
	}
	var result op.Result
	err = json.Unmarshal(record.Result, &result)
	return result, err
}

// Transition 用已读版本执行比较并交换；过期版本返回 conflict。
func (m *Manager) Transition(ctx context.Context, id ids.WorkID, version int64, to State) error {
	return m.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		record, err := get(ctx, tx, id)
		if err != nil {
			return err
		}
		if record.Version != version {
			return errs.New(errs.Conflict, "version_conflict", "长任务版本已改变")
		}
		return m.update(ctx, tx, record, to, nil)
	})
}

// RequestCancel 只记录取消请求并通知真实 worker；终态任务保持原结果。
func (m *Manager) RequestCancel(ctx context.Context, id ids.WorkID) error {
	err := m.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		record, err := get(ctx, tx, id)
		if err != nil {
			return err
		}
		state := State(record.State)
		if terminal(state) || state == CancelRequested {
			return nil
		}
		if state == Unknown {
			return errs.New(errs.Precondition, "work_unknown", "未知任务须先对账，不能宣称已取消")
		}
		return m.update(ctx, tx, record, CancelRequested, nil)
	})
	if err != nil {
		return err
	}
	m.mu.Lock()
	w := m.workers[id]
	m.mu.Unlock()
	if w != nil {
		w.handle.requestCancel()
	}
	return nil
}

func (m *Manager) emit(ctx context.Context, id ids.WorkID, operation ids.OpID, state State) error {
	data, err := json.Marshal(map[string]any{"state": state})
	if err != nil {
		return err
	}
	return m.store.Emit(ctx, event.Event{Type: event.WorkStateChanged, Resource: string(id), Op: operation, Data: data})
}

func (m *Manager) update(ctx context.Context, tx *sql.Tx, record host.WorkRecord, to State, result *op.Result) error {
	if err := Transition(State(record.State), to); err != nil {
		obs.Log(ctx).ErrorContext(ctx, "work.invalid_transition", "work", record.ID, "from", record.State, "to", to)
		return err
	}
	now := time.Now().UTC().UnixMilli()
	var ended any
	if terminal(to) {
		ended = now
	}
	var raw, code, reason, side any
	if result != nil {
		b, err := json.Marshal(result)
		if err != nil {
			return err
		}
		raw = string(b)
		if result.Err != nil {
			code = string(result.Err.Code)
			reason = result.Err.Reason
			side = string(result.Err.SideEffect)
		}
	}
	res, err := tx.ExecContext(ctx, `UPDATE work SET state=?,result=coalesce(?,result),code=?,reason=?,side_effect=?,updated_at=?,ended_at=?,version=version+1 WHERE id=? AND version=?`, to, raw, code, reason, side, now, ended, record.ID, record.Version)
	if err = store.CheckVersion(res, err); err != nil {
		return err
	}
	return m.emit(ctx, record.ID, record.Op, to)
}

// Complete 写入已通过实际观察确认的最终结果，供对账实现调用。
func (m *Manager) Complete(ctx context.Context, id ids.WorkID, data any, callErr error) error {
	_, err := m.complete(ctx, id, data, callErr, false, nil)
	return err
}

func (m *Manager) complete(ctx context.Context, id ids.WorkID, data any, callErr error, resumed bool, h *Handle) (op.Result, error) {
	var result op.Result
	err := m.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		record, err := get(ctx, tx, id)
		if err != nil {
			return err
		}
		if h != nil {
			if err := h.checkVersion(record); err != nil {
				return err
			}
		}
		if terminal(State(record.State)) {
			return errs.New(errs.Conflict, "work_already_terminal", "长任务已经终结")
		}
		result = op.Result{Op: record.Op, Data: data, Err: errs.Normalize(callErr)}
		var unresolved int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM work_attempt WHERE work=? AND state IN ('intended','started','unknown')`, id).Scan(&unresolved); err != nil {
			return err
		}
		if unresolved > 0 {
			result.Err = unknown("attempt_unresolved")
		}
		to := Succeeded
		if result.Err != nil {
			to = Failed
			if result.Err.Code == errs.Cancelled {
				to = Cancelled
			}
			if result.Err.Code == errs.UnknownOutcome {
				to = Unknown
			}
			copy := *result.Err
			result.Err = &copy
			result.Err.Op = record.Op
		}
		if State(record.State) == to && to == Unknown {
			b, err := json.Marshal(result)
			if err != nil {
				return err
			}
			res, err := tx.ExecContext(ctx, `UPDATE work SET result=?,code=?,reason=?,side_effect=?,updated_at=?,version=version+1 WHERE id=? AND version=?`, string(b), result.Err.Code, result.Err.Reason, result.Err.SideEffect, time.Now().UnixMilli(), id, record.Version)
			return store.CheckVersion(res, err)
		}
		if err := m.update(ctx, tx, record, to, &result); err != nil {
			return err
		}
		if resumed {
			_, err = tx.ExecContext(ctx, `UPDATE op_log SET (ended_at,code,reason,side_effect)=(SELECT updated_at,code,reason,side_effect FROM work WHERE id=?) WHERE id=?`, id, record.Op)
		}
		return err
	})
	return result, err
}

func unknown(reason string) *errs.Error {
	e := errs.New(errs.UnknownOutcome, reason, "任务结果不明，请查询原操作并核对外部状态")
	e.SideEffect = errs.SideEffectPossible
	return e
}

const columns = `id,op,name,plugin,coalesce(provider_ref,''),config_version,coalesce(principal,''),coalesce(workspace,''),state,coalesce(stage,''),progress_done,progress_total,coalesce(result,''),version,created_at,updated_at,ended_at`

func get(ctx context.Context, tx *sql.Tx, id ids.WorkID) (host.WorkRecord, error) {
	var r host.WorkRecord
	var done, total, ended sql.NullInt64
	var created, updated int64
	var result string
	err := tx.QueryRowContext(ctx, `SELECT `+columns+` FROM work WHERE id=?`, id).Scan(&r.ID, &r.Op, &r.Name, &r.Plugin, &r.ProviderRef, &r.ConfigVersion, &r.Principal, &r.Workspace, &r.State, &r.Stage, &done, &total, &result, &r.Version, &created, &updated, &ended)
	if errors.Is(err, sql.ErrNoRows) {
		return r, errs.New(errs.NotFound, "work_not_found", "长任务不存在")
	}
	if err != nil {
		return r, err
	}
	if done.Valid || total.Valid {
		r.Progress = &host.Progress{Done: done.Int64, Total: total.Int64}
	}
	if result != "" {
		r.Result = json.RawMessage(result)
	}
	r.CreatedAt = time.UnixMilli(created).UTC()
	r.UpdatedAt = time.UnixMilli(updated).UTC()
	if ended.Valid {
		at := time.UnixMilli(ended.Int64).UTC()
		r.EndedAt = &at
	}
	return r, nil
}
