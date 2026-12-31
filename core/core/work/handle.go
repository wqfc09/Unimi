package work

import (
	"context"
	"database/sql"
	"encoding/json"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/obs"
	"github.com/wqfc09/unimi/core/core/store"
)

// Handle 是本进程正在执行的任务能力，Stage 的持久化失败在收尾时显式报告。
type Handle struct {
	manager      *Manager
	id           ids.WorkID
	op           ids.OpID
	ctx          context.Context
	cancel       context.CancelFunc
	cancelled    chan struct{}
	once         sync.Once
	mu           sync.Mutex
	err          error
	lastProgress time.Time
	version      atomic.Int64
}

var _ host.WorkHandle = (*Handle)(nil)

// ID 返回完整长任务标识。
func (h *Handle) ID() ids.WorkID { return h.id }

// Cancelled 在取消请求持久化后关闭，不表示外部进程已经停止。
func (h *Handle) Cancelled() <-chan struct{} { return h.cancelled }
func (h *Handle) requestCancel()             { h.once.Do(func() { close(h.cancelled); h.cancel() }) }
func (h *Handle) failure() error             { h.mu.Lock(); defer h.mu.Unlock(); return h.err }

// 持久计划的执行权随认领版本推进。取消请求只禁止新步骤，允许当前执行者收尾。
func (h *Handle) checkVersion(r host.WorkRecord) error {
	v := h.version.Load()
	if v == 0 || r.Version == v || (State(r.State) == CancelRequested && r.Version == v+1) {
		return nil
	}
	return errs.New(errs.Conflict, "work_fenced", "任务已由新一代执行者接管")
}

// Stage 更新阶段与进度；数据库每次保存，进度事件每秒最多一条。
func (h *Handle) Stage(name string, progress *host.Progress) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(h.ctx), 5*time.Second)
	defer cancel()
	now := time.Now().UTC()
	var nextVersion int64
	emit := now.Sub(h.lastProgress) >= time.Second
	err := h.manager.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		record, err := get(ctx, tx, h.id)
		if err != nil {
			return err
		}
		if err := h.checkVersion(record); err != nil {
			return err
		}
		if terminal(State(record.State)) || State(record.State) == Unknown {
			return errs.New(errs.Precondition, "work_not_running", "任务未在本进程执行")
		}
		var done, total any
		if progress != nil {
			done = progress.Done
			total = progress.Total
		}
		res, err := tx.ExecContext(ctx, `UPDATE work SET stage=?,progress_done=?,progress_total=?,updated_at=?,version=version+1 WHERE id=? AND version=?`, name, done, total, now.UnixMilli(), h.id, record.Version)
		if err = store.CheckVersion(res, err); err != nil {
			return err
		}
		nextVersion = record.Version + 1
		if !emit {
			return nil
		}
		data, err := json.Marshal(struct {
			Stage    string         `json:"stage"`
			Progress *host.Progress `json:"progress,omitempty"`
		}{name, progress})
		if err != nil {
			return err
		}
		return h.manager.store.Emit(ctx, event.Event{Type: event.WorkProgress, Resource: string(h.id), Op: h.op, Data: data})
	})
	if err != nil {
		h.err = err
		h.cancel()
		obs.Log(h.ctx).ErrorContext(h.ctx, "work.stage_failed", "work", h.id, "error", err)
	} else {
		if h.version.Load() != 0 {
			h.version.Store(nextVersion)
		}
		if emit {
			h.lastProgress = now
		}
	}
}

// Intent 在外部副作用之前持久化 started 尝试；写入失败时调用方不得执行副作用。
func (h *Handle) Intent(kind string, data any) (host.AttemptID, error) {
	if err := h.failure(); err != nil {
		return "", err
	}
	return h.manager.intent(h.ctx, h, kind, data)
}

func (m *Manager) intent(ctx context.Context, h *Handle, kind string, data any) (host.AttemptID, error) {
	id := h.id
	if kind == "" {
		return "", errs.New(errs.InvalidInput, "attempt_kind_required", "副作用尝试需要种类")
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return "", errs.Wrap(err, errs.InvalidInput, "invalid_attempt_intent", "副作用意图无法编码")
	}
	attempt := ids.NewAttempt()
	err = m.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		record, err := get(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := h.checkVersion(record); err != nil {
			return err
		}
		if State(record.State) != Running {
			return errs.New(errs.Precondition, "work_not_running", "任务未运行，禁止执行新副作用")
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO work_attempt(id,work,ordinal,kind,intent,state,started_at) SELECT ?,?,coalesce(max(ordinal),0)+1,?,?, 'started',? FROM work_attempt WHERE work=?`, attempt, id, kind, string(raw), time.Now().UTC().UnixMilli(), id)
		return err
	})
	return attempt, err
}

// Outcome 记录该任务尝试的真实结果，使用独立有界上下文保证取消后仍能收尾。
func (h *Handle) Outcome(attempt host.AttemptID, data any, callErr error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(h.ctx), 5*time.Second)
	defer cancel()
	return h.manager.outcome(ctx, h.id, attempt, data, callErr, h)
}

// Outcome 供执行器或明确的重启对账实现回报副作用真实结果。
func (m *Manager) Outcome(ctx context.Context, id ids.WorkID, attempt host.AttemptID, data any, callErr error) error {
	return m.outcome(ctx, id, attempt, data, callErr, nil)
}

func (m *Manager) outcome(ctx context.Context, id ids.WorkID, attempt host.AttemptID, data any, callErr error, h *Handle) error {
	return m.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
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
			return errs.New(errs.Precondition, "work_already_terminal", "任务已经终结")
		}
		var prior string
		if err := tx.QueryRowContext(ctx, `SELECT state FROM work_attempt WHERE id=? AND work=?`, attempt, id).Scan(&prior); err != nil {
			if err == sql.ErrNoRows {
				return errs.New(errs.NotFound, "attempt_not_found", "副作用尝试不存在")
			}
			return err
		}
		if prior != "started" && prior != "intended" && prior != "unknown" {
			return errs.New(errs.Conflict, "attempt_already_terminal", "副作用尝试已有最终结果")
		}
		result := op.Result{Op: record.Op, Data: data, Err: errs.Normalize(callErr)}
		state := "succeeded"
		var ended any = time.Now().UTC().UnixMilli()
		if result.Err != nil {
			copy := *result.Err
			result.Err = &copy
			result.Err.Op = record.Op
			state = "failed"
			if result.Err.Code == errs.UnknownOutcome {
				state = "unknown"
				ended = nil
			}
		}
		raw, err := json.Marshal(result)
		if err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE work_attempt SET state=?,result=?,ended_at=? WHERE id=? AND work=? AND state=?`, state, string(raw), ended, attempt, id, prior)
		return store.CheckVersion(res, err)
	})
}

func attempts(ctx context.Context, tx *sql.Tx, id ids.WorkID) ([]host.AttemptRecord, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id,work,ordinal,kind,intent,state,coalesce(result,''),started_at,ended_at FROM work_attempt WHERE work=? ORDER BY ordinal`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []host.AttemptRecord
	for rows.Next() {
		var a host.AttemptRecord
		var intent, raw string
		var started, ended sql.NullInt64
		if err := rows.Scan(&a.ID, &a.Work, &a.Ordinal, &a.Kind, &intent, &a.State, &raw, &started, &ended); err != nil {
			return nil, err
		}
		a.Intent = json.RawMessage(intent)
		if raw != "" {
			a.Result = json.RawMessage(raw)
		}
		if started.Valid {
			at := time.UnixMilli(started.Int64).UTC()
			a.StartedAt = &at
		}
		if ended.Valid {
			at := time.UnixMilli(ended.Int64).UTC()
			a.EndedAt = &at
		}
		result = append(result, a)
	}
	return result, rows.Err()
}
