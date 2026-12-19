package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/contract/roles/runtime"
)

// CompletionCleanup 仅由可信宿主装配。返回 nil 表示已确认会话结束、沙箱整树停止、
// 临时模型/MCP/环境授权撤销与运行租约释放；每项副作用须使用 Work 的 Intent/Outcome。
// 应先请求并核验运行时 EndThread，再停止承载它的节点，保留历史、Session 与成果。
// 无法确认时返回错误；重试必须核对已有事实，不能重新启动或恢复线程。
type CompletionCleanup func(context.Context, CompletionBinding, host.WorkHandle) error

// CompletionBinding 全部来自已持久的线程记录，不接收调用者声称的清理结果。
type CompletionBinding struct {
	Thread, Identity, Instance, Node, Workspace string
	Sandbox, Checkout, StartWork, CreatorRef    string
	Replica                                     ReplicaBinding
	Runtime                                     runtime.ThreadRef
}

type CompleteInput struct {
	Thread  string `json:"thread"`
	Plan    string `json:"plan,omitempty"`
	Handoff string `json:"handoff,omitempty"`
}

type CompleteOutput struct {
	Thread      string `json:"thread"`
	State       string `json:"state"`
	Note        string `json:"note"`
	CompletedAt int64  `json:"completed_at"`
}

type completionRecord struct {
	plan, handoff, note, work string
	version                   int64
}

func (m *Module) threadComplete(ctx context.Context, args any, w host.WorkHandle) (result any, resultErr error) {
	in := args.(CompleteInput)
	m.mu.Lock()
	defer m.mu.Unlock()
	binding, state, completedAt, err := m.completionBinding(ctx, in.Thread)
	if err != nil {
		return nil, err
	}
	if _, err = m.workspace(ctx, binding.Workspace); err != nil {
		return nil, err
	}
	caller, err := m.h.Caller(ctx)
	if err != nil {
		return nil, err
	}
	if err = validateCaller(caller); err != nil {
		return nil, err
	}
	if kind, _, parseErr := ids.Parse(binding.CreatorRef); parseErr != nil || (kind != ids.KindThread && kind != ids.KindSession) {
		return nil, errs.New(errs.Precondition, "creator_ref_required", "收尾需要原线程的可信创建者路由")
	}
	if caller.AgentThread != "" && caller.AgentThread != binding.Thread {
		if caller.AgentThread != binding.CreatorRef {
			return nil, errs.New(errs.PermissionDenied, "completion_manager_required", "Agent只能提交自身或管理其直接创建的线程")
		}
		if _, err = m.loadCreatorThread(ctx, caller.AgentThread, binding.Workspace); err != nil {
			return nil, err
		}
	}
	var record completionRecord
	err = m.store.DB().QueryRowContext(ctx, `SELECT plan,plan_version,handoff,coalesce(note,''),work FROM p_agent_completion WHERE thread=?`, in.Thread).Scan(&record.plan, &record.version, &record.handoff, &record.note, &record.work)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, storage(err)
	}
	exists := err == nil
	var attempt host.AttemptID
	if w != nil && w.ID() != "" {
		attempt, err = w.Intent("agent.complete", map[string]string{"thread": in.Thread, "plan": in.Plan, "workspace": binding.Workspace})
		if err != nil {
			return nil, err
		}
		defer func() {
			if err := w.Outcome(attempt, result, resultErr); err != nil {
				resultErr = errs.Wrap(err, errs.UnknownOutcome, "completion_persistence_pending", "收尾任务结果尚未持久确认，需核对原线程")
			}
		}()
	}
	if completedAt.Valid {
		if state != "ended" || !exists || record.note == "" {
			return nil, errs.New(errs.Precondition, "completion_record_incomplete", "已结束线程缺少可核验的正常收尾记录")
		}
		m.notifyCompleted(in.Thread)
		return CompleteOutput{Thread: in.Thread, State: state, Note: record.note, CompletedAt: completedAt.Int64}, nil
	}
	if state == "ended" || state == "packed" {
		return nil, errs.New(errs.Precondition, "thread_unavailable", "线程已结束或归档，无法执行正常收尾")
	}
	if m.config.CompletionCleanup == nil {
		return nil, errs.New(errs.Precondition, "completion_cleanup_unavailable", "尚未装配可确认所有执行资源释放的可信清理器")
	}
	if w == nil || w.ID() == "" {
		return nil, errs.New(errs.Precondition, "completion_work_required", "收尾必须通过可记录副作用的持久任务执行")
	}
	var children int
	if err = m.store.DB().QueryRowContext(ctx, `SELECT count(*) FROM p_agent_thread WHERE creator_ref=? AND completed_at IS NULL`, in.Thread).Scan(&children); err != nil {
		return nil, storage(err)
	}
	if children > 0 {
		return nil, errs.New(errs.Precondition, "children_pending", "创建者仍有未完成收尾的子线程").With("children", children)
	}
	if !exists {
		if state == "completing" {
			return nil, errs.New(errs.Precondition, "completion_record_missing", "收尾中的线程缺少原始交接记录，需人工核对")
		}
		if in.Plan == "" || strings.TrimSpace(in.Handoff) == "" {
			return nil, errs.New(errs.Precondition, "plan_unreconciled", "收尾需要本线程已核实完成的计划与最终交接")
		}
		record, err = m.prepareCompletion(ctx, binding, in, w)
		if err != nil {
			return nil, err
		}
	} else if (in.Plan != "" && in.Plan != record.plan) || (in.Handoff != "" && in.Handoff != record.handoff) {
		return nil, errs.New(errs.Conflict, "completion_binding_immutable", "收尾重试必须使用首次保存的计划与交接")
	}
	if record.note == "" {
		var saved struct {
			Note struct {
				ID string `json:"id"`
			} `json:"note"`
		}
		if err = m.completionCall(ctx, "note.add", "agent-complete-note:"+in.Thread, map[string]string{"kind": "handoff", "scope": "session", "scope_ref": in.Thread, "body": record.handoff}, &saved); err != nil {
			return nil, errs.Wrap(err, errs.UnknownOutcome, "completion_handoff_pending", "交接尚未确认保存，线程保持收尾中")
		}
		if kind, _, parseErr := ids.Parse(saved.Note.ID); parseErr != nil || kind != ids.KindNote {
			return nil, errs.New(errs.UnknownOutcome, "completion_handoff_pending", "协作操作未返回有效交接编号，线程保持收尾中")
		}
		record.note = saved.Note.ID
		if err = m.store.Tx(ctx, func(tx host.Tx) error {
			if _, err := tx.ExecContext(ctx, `UPDATE p_agent_completion SET note=? WHERE thread=?`, record.note, in.Thread); err != nil {
				return storage(err)
			}
			_, err := tx.ExecContext(ctx, `UPDATE p_agent_thread SET handoff_note=? WHERE id=?`, record.note, in.Thread)
			return err
		}); err != nil {
			return nil, errs.Wrap(err, errs.UnknownOutcome, "completion_handoff_pending", "交接引用尚未确认保存，线程保持收尾中")
		}
	}
	w.Stage("release_execution_resources", nil)
	if err = m.config.CompletionCleanup(ctx, binding, w); err != nil {
		return nil, errs.Wrap(err, errs.UnknownOutcome, "agent_cleanup_pending", "执行资源释放尚未全部确认，线程保持收尾中")
	}
	completed := now()
	err = m.store.Tx(ctx, func(tx host.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE p_agent_completion SET cleaned_at=? WHERE thread=?`, completed, in.Thread); err != nil {
			return storage(err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE p_agent_thread SET state='ended',background_pending=0,completed_at=?,ended_at=?,complete_kind='agent',version=version+1 WHERE id=? AND state='completing' AND completed_at IS NULL`, completed, completed, in.Thread); err != nil {
			return storage(err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE p_agent_turn SET state='cancelled',ended_at=? WHERE thread=? AND state IN ('queued','starting','running','interrupt_requested','unknown')`, completed, in.Thread); err != nil {
			return storage(err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE p_agent_request SET state='expired',resolved_at=? WHERE thread=? AND state IN ('open','not_resumable')`, completed, in.Thread); err != nil {
			return storage(err)
		}
		var version int64
		if err := tx.QueryRowContext(ctx, `SELECT version FROM p_agent_thread WHERE id=?`, in.Thread).Scan(&version); err != nil {
			return storage(err)
		}
		return tx.Emit(ctx, event.Event{ID: ids.NewEvent(), Type: event.AgentThreadCompleted, At: time.UnixMilli(completed).UTC(), Node: binding.Node, Resource: in.Thread, Seq: version, Data: []byte(encode(map[string]any{"thread": in.Thread, "state": "ended", "creator_ref": binding.CreatorRef, "plan": record.plan, "note": record.note, "complete_work": record.work, "completed_at": completed}))})
	})
	if err != nil {
		return nil, errs.Wrap(err, errs.UnknownOutcome, "completion_persistence_pending", "资源已释放，收尾记录尚待核对，禁止恢复执行")
	}
	if cancel := m.watches[in.Thread]; cancel != nil {
		cancel()
		delete(m.watches, in.Thread)
	}
	m.notifyCompleted(in.Thread)
	return CompleteOutput{Thread: in.Thread, State: "ended", Note: record.note, CompletedAt: completed}, nil
}

type completionPlan struct {
	ID        string `json:"id"`
	Workspace string `json:"workspace"`
	Session   string `json:"session"`
	Goal      string `json:"goal"`
	State     string `json:"state"`
	Version   int64  `json:"version"`
	Steps     []struct {
		Ordinal   int     `json:"ordinal"`
		Title     string  `json:"title"`
		State     string  `json:"state"`
		ClaimedBy *string `json:"claimed_by,omitempty"`
		Lease     *string `json:"lease,omitempty"`
		Evidence  *string `json:"evidence,omitempty"`
	} `json:"steps"`
}

func (m *Module) prepareCompletion(ctx context.Context, binding CompletionBinding, in CompleteInput, w host.WorkHandle) (completionRecord, error) {
	var plan struct {
		Plan completionPlan `json:"plan"`
	}
	if err := m.completionCall(ctx, "plan.get", "", map[string]string{"plan": in.Plan}, &plan); err != nil {
		return completionRecord{}, errs.Wrap(err, errs.Precondition, "plan_unreconciled", "无法读取本线程的完成计划")
	}
	p := plan.Plan
	if p.ID != in.Plan || p.Workspace != binding.Workspace || p.Session != binding.Thread || p.State != "done" || p.Version < 1 || len(p.Steps) == 0 {
		return completionRecord{}, errs.New(errs.Precondition, "plan_unreconciled", "计划必须属于本线程与Workspace，并已核实完成")
	}
	// 通过原协作入口重核 Work 证据；仅有 plan.get 的 done 声明不能替代事实校验。
	if err := m.completionCall(ctx, "plan.update", "agent-complete-plan:"+in.Thread+":"+strconv.FormatInt(p.Version, 10), map[string]any{"plan": p.ID, "workspace": p.Workspace, "session": p.Session, "goal": p.Goal, "state": p.State, "expected_version": p.Version, "steps": p.Steps}, &plan); err != nil {
		return completionRecord{}, errs.Wrap(err, errs.Precondition, "plan_unreconciled", "计划步骤与完成证据尚未核对通过")
	}
	if plan.Plan.ID != p.ID || plan.Plan.State != "done" || plan.Plan.Version != p.Version+1 || plan.Plan.Session != binding.Thread || plan.Plan.Workspace != binding.Workspace {
		return completionRecord{}, errs.New(errs.Precondition, "plan_unreconciled", "协作入口未返回匹配的已核实计划")
	}
	r := completionRecord{plan: in.Plan, version: plan.Plan.Version, handoff: in.Handoff, work: string(w.ID())}
	err := m.store.Tx(ctx, func(tx host.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO p_agent_completion(thread,plan,plan_version,handoff,work,requested_at) VALUES(?,?,?,?,?,?)`, in.Thread, r.plan, r.version, r.handoff, r.work, now()); err != nil {
			return storage(err)
		}
		_, err := tx.ExecContext(ctx, `UPDATE p_agent_thread SET state='completing',version=version+1 WHERE id=? AND completed_at IS NULL`, in.Thread)
		return err
	})
	return r, err
}

func (m *Module) completionBinding(ctx context.Context, thread string) (CompletionBinding, string, sql.NullInt64, error) {
	var b CompletionBinding
	var state string
	var completed sql.NullInt64
	err := m.store.DB().QueryRowContext(ctx, `SELECT id,identity,instance,node,coalesce(workspace,''),coalesce(sandbox,''),coalesce(checkout,''),coalesce(work,''),coalesce(creator_ref,''),coalesce(replica_id,''),coalesce(replica_baseline,''),coalesce(replica_owner,''),coalesce(replica_lease,''),coalesce(runtime_instance,''),coalesce(runtime_id,''),coalesce(native_id,''),state,completed_at FROM p_agent_thread WHERE id=?`, thread).Scan(&b.Thread, &b.Identity, &b.Instance, &b.Node, &b.Workspace, &b.Sandbox, &b.Checkout, &b.StartWork, &b.CreatorRef, &b.Replica.ID, &b.Replica.Baseline, &b.Replica.Owner, &b.Replica.Lease, &b.Runtime.Instance, &b.Runtime.ID, &b.Runtime.NativeID, &state, &completed)
	if err != nil {
		return b, state, completed, recordError(err, "thread")
	}
	return b, state, completed, nil
}

func (m *Module) completionCall(ctx context.Context, name, key string, args, result any) error {
	body, err := json.Marshal(args)
	if err != nil {
		return storage(err)
	}
	r := m.h.Call(ctx, op.Request{Name: name, Args: body, IdempotencyKey: key})
	if r.Err != nil {
		return r.Err
	}
	body, err = json.Marshal(r.Data)
	if err == nil {
		err = json.Unmarshal(body, result)
	}
	if err != nil || string(body) == "null" {
		return errs.New(errs.Precondition, "completion_fact_unavailable", "协作操作没有返回可核验的计划或交接事实")
	}
	return nil
}
