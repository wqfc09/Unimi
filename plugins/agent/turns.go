package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/roles/runtime"
)

func (m *Module) ref(ctx context.Context, id string) (runtime.ThreadRef, error) {
	var ref runtime.ThreadRef
	err := m.store.DB().QueryRowContext(ctx, `SELECT coalesce(runtime_instance,''),coalesce(runtime_id,''),coalesce(native_id,'') FROM p_agent_thread WHERE id=?`, id).Scan(&ref.Instance, &ref.ID, &ref.NativeID)
	if err != nil {
		return ref, recordError(err, "thread")
	}
	return ref, nil
}
func (m *Module) active(ctx context.Context, thread string) (TurnOutput, runtime.TurnRef, error) {
	var out TurnOutput
	var ref runtime.TurnRef
	var rid, native sql.NullString
	err := m.store.DB().QueryRowContext(ctx, `SELECT id,state,runtime_id,native_id FROM p_agent_turn WHERE thread=? AND state IN ('starting','running','interrupt_requested','unknown') ORDER BY ordinal DESC LIMIT 1`, thread).Scan(&out.Turn, &out.State, &rid, &native)
	if err != nil {
		return out, ref, err
	}
	ref.Thread, err = m.ref(ctx, thread)
	ref.ID = rid.String
	ref.NativeID = native.String
	return out, ref, err
}
func (m *Module) turnStart(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	in := args.(TurnInput)
	t, err := m.get(ctx, in.Thread, true)
	if err != nil {
		return nil, err
	}
	if err = m.authorizeThreadManager(ctx, t, false); err != nil {
		return nil, err
	}
	if err = ensureThreadAcceptsControl(t); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Message) == "" {
		return nil, errs.New(errs.InvalidInput, "message_required", "回合消息不能为空")
	}
	if _, _, err = m.active(ctx, in.Thread); err == nil {
		return nil, errs.New(errs.Precondition, "thread_busy", "前一回合尚未确认终结")
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, storage(err)
	}
	if t.BackgroundPending {
		if t.State != "idle" && t.State != "waiting" {
			return nil, errs.New(errs.Precondition, "thread_busy", "线程忙碌，不能认领后台工作")
		}
		if err = m.verifyBackgroundClaim(ctx, t); err != nil {
			return nil, err
		}
	} else if t.State != "idle" {
		return nil, errs.New(errs.Precondition, "thread_busy", "线程忙碌，可调用 agent.turn.steer 插话或排队")
	}
	out, err := m.enqueue(ctx, in.Thread, in.Message)
	if err != nil {
		return nil, err
	}
	if err = m.dispatch(ctx, t, out.Turn); err != nil {
		return nil, err
	}
	return TurnOutput{Turn: out.Turn, State: "starting"}, nil
}
func (m *Module) turnSteer(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	in := args.(TurnInput)
	t, err := m.get(ctx, in.Thread, true)
	if err != nil {
		return nil, err
	}
	if err = m.authorizeThreadManager(ctx, t, false); err != nil {
		return nil, err
	}
	if err = ensureThreadAcceptsControl(t); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Message) == "" {
		return nil, errs.New(errs.InvalidInput, "message_required", "回合消息不能为空")
	}
	r, err := m.runtimeForThread(ctx, t)
	if err != nil {
		return nil, err
	}
	out, ref, activeErr := m.active(ctx, t.ID)
	if activeErr != nil && !errors.Is(activeErr, sql.ErrNoRows) {
		return nil, storage(activeErr)
	}
	if activeErr == nil && r.Info().Caps.Turns.Steer && out.State == "running" {
		if err = r.SteerTurn(ctx, ref, runtime.Message{Role: "user", Text: in.Message}); err != nil {
			return nil, err
		}
		if err = m.appendInput(ctx, out.Turn, in.Message); err != nil {
			return nil, err
		}
		if err = m.watch(ctx, t.ID, r); err != nil {
			return nil, err
		}
		return TurnOutput{Turn: out.Turn, State: "steered"}, nil
	}
	// 没有插话能力时由编排层排队，运行时无需声明原生队列能力。
	queued, err := m.enqueue(ctx, t.ID, in.Message)
	if err != nil {
		return nil, err
	}
	if t.State == "idle" && !t.BackgroundPending && errors.Is(activeErr, sql.ErrNoRows) {
		if err = m.dispatch(ctx, t, queued.Turn); err != nil {
			return nil, err
		}
		queued.State = "starting"
	}
	return queued, nil
}
func (m *Module) enqueue(ctx context.Context, thread, text string) (TurnOutput, error) {
	var out TurnOutput
	err := m.store.Tx(ctx, func(tx host.Tx) error {
		var err error
		out, err = enqueueTx(ctx, tx, thread, text)
		return err
	})
	return out, err
}
func enqueueTx(ctx context.Context, tx host.Tx, thread, text string) (TurnOutput, error) {
	id, item := newID("trn_"), newID("itm_")
	if _, err := tx.ExecContext(ctx, `INSERT INTO p_agent_turn(id,thread,ordinal,input_ref,state) SELECT ?,?,coalesce(max(ordinal),0)+1,?,'queued' FROM p_agent_turn WHERE thread=?`, id, thread, item, thread); err != nil {
		return TurnOutput{}, storage(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO p_agent_item(id,turn,ordinal,kind,status,data,created_at) VALUES(?,?,0,'user_message','done',?,?)`, item, id, encode(runtime.Message{Role: "user", Text: text}), now()); err != nil {
		return TurnOutput{}, storage(err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE p_agent_thread SET last_input_at=?,version=version+1 WHERE id=?`, now(), thread); err != nil {
		return TurnOutput{}, storage(err)
	}
	return TurnOutput{Turn: id, State: "queued"}, nil
}
func (m *Module) appendInput(ctx context.Context, turn, text string) error {
	_, err := m.store.DB().ExecContext(ctx, `INSERT INTO p_agent_item(id,turn,ordinal,kind,status,data,created_at) SELECT ?,?,coalesce(max(ordinal),0)+1,'user_message','done',?,? FROM p_agent_item WHERE turn=?`, newID("itm_"), turn, encode(runtime.Message{Role: "user", Text: text}), now(), turn)
	if err != nil {
		return storage(err)
	}
	return nil
}
func (m *Module) dispatch(ctx context.Context, t Thread, id string) error {
	r, err := m.runtimeForThread(ctx, t)
	if err != nil {
		return err
	}
	ref, err := m.ref(ctx, t.ID)
	if err != nil {
		return err
	}
	var raw string
	if err = m.store.DB().QueryRowContext(ctx, `SELECT i.data FROM p_agent_turn t JOIN p_agent_item i ON i.id=t.input_ref WHERE t.id=?`, id).Scan(&raw); err != nil {
		return storage(err)
	}
	var msg runtime.Message
	if err = json.Unmarshal([]byte(raw), &msg); err != nil {
		return storage(err)
	}
	if err = m.store.Tx(ctx, func(tx host.Tx) error {
		result, e := tx.ExecContext(ctx, `UPDATE p_agent_turn SET state='starting' WHERE id=? AND state='queued'`, id)
		if e != nil {
			return storage(e)
		}
		n, e := result.RowsAffected()
		if e != nil {
			return storage(e)
		}
		if n != 1 {
			return errs.New(errs.Conflict, "turn_already_dispatched", "回合已被调度，不能重复启动")
		}
		_, e = tx.ExecContext(ctx, `UPDATE p_agent_thread SET state='running',version=version+1 WHERE id=?`, t.ID)
		return e
	}); err != nil {
		return err
	}
	tr, err := r.StartTurn(ctx, ref, runtime.TurnInput{Message: msg})
	if err != nil {
		// 已持久记录调用意图；失败后保留 unknown，恢复只观察，禁止自动重发。
		if _, saveErr := m.store.DB().ExecContext(ctx, `UPDATE p_agent_turn SET state='unknown' WHERE id=?`, id); saveErr != nil {
			return storage(saveErr)
		}
		return err
	}
	if tr.Thread != ref || tr.ID == "" || tr.NativeID == "" {
		return errs.New(errs.UnknownOutcome, "turn_reference_invalid", "运行时返回的回合引用无法关联，需人工核对")
	}
	if _, err = m.store.DB().ExecContext(ctx, `UPDATE p_agent_turn SET runtime_id=?,native_id=? WHERE id=?`, tr.ID, tr.NativeID, id); err != nil {
		return storage(err)
	}
	return m.watch(ctx, t.ID, r)
}
func (m *Module) turnInterrupt(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	thread := args.(ThreadInput).Thread
	t, err := m.get(ctx, thread, true)
	if err != nil {
		return nil, err
	}
	if err = m.authorizeThreadManager(ctx, t, true); err != nil {
		return nil, err
	}
	if err = ensureThreadAcceptsControl(t); err != nil {
		return nil, err
	}
	out, ref, err := m.active(ctx, thread)
	if err != nil {
		return nil, recordError(err, "active_turn")
	}
	var started sql.NullInt64
	if err = m.store.DB().QueryRowContext(ctx, `SELECT started_at FROM p_agent_turn WHERE id=?`, out.Turn).Scan(&started); err != nil {
		return nil, storage(err)
	}
	if _, err = m.store.DB().ExecContext(ctx, `UPDATE p_agent_turn SET state='interrupt_requested' WHERE id=?`, out.Turn); err != nil {
		return nil, storage(err)
	}
	out.State = "interrupt_requested"
	if !started.Valid {
		return out, nil
	}
	r, err := m.runtimeForThread(ctx, t)
	if err != nil {
		return out, err
	}
	if err = r.InterruptTurn(ctx, ref); err != nil {
		return out, err
	}
	return out, m.watch(ctx, thread, r)
}
func (m *Module) requestRespond(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	in := args.(RespondInput)
	var thread, native, raw, state, kind string
	var previous sql.NullString
	if err := m.store.DB().QueryRowContext(ctx, `SELECT thread,native_request_id,options,state,kind,answer FROM p_agent_request WHERE id=?`, in.Request).Scan(&thread, &native, &raw, &state, &kind, &previous); err != nil {
		return nil, recordError(err, "request")
	}
	t, err := m.get(ctx, thread, true)
	if err != nil {
		return nil, err
	}
	if err = m.authorizeThreadManager(ctx, t, false); err != nil {
		return nil, err
	}
	if err = ensureThreadAcceptsControl(t); err != nil {
		return nil, err
	}
	if state != "open" {
		return nil, errs.New(errs.Precondition, state, "审批请求当前无法回答")
	}
	var options []runtime.Option
	if err = json.Unmarshal([]byte(raw), &options); err != nil {
		return nil, storage(err)
	}
	valid := kind == "question" && len(options) == 0 && in.OptionID == "" && (in.Text != "" || len(in.Fields) > 0)
	for _, o := range options {
		if o.ID == in.OptionID {
			valid = true
			break
		}
	}
	if !valid {
		return nil, errs.New(errs.InvalidInput, "option_unknown", "选项 ID 必须原样取自审批请求")
	}
	ref, err := m.ref(ctx, thread)
	if err != nil {
		return nil, err
	}
	r, err := m.runtimeForThread(ctx, t)
	if err != nil {
		return nil, err
	}
	answer := runtime.Answer{OptionID: in.OptionID, Text: in.Text, Fields: in.Fields}
	// 先登记回答意图，崩溃与未知结果都不会自动重发审批决定。
	if previous.Valid {
		if previous.String != encode(answer) {
			return nil, errs.New(errs.Conflict, "request_answer_pending", "已有不同回答等待运行时确认")
		}
		return Request{ID: in.Request, State: "open", Options: options}, nil
	}
	if _, err = m.store.DB().ExecContext(ctx, `UPDATE p_agent_request SET answer=? WHERE id=?`, encode(answer), in.Request); err != nil {
		return nil, storage(err)
	}
	if err = r.Respond(ctx, runtime.RequestRef{Thread: ref, ID: native}, answer); err != nil {
		return nil, err
	}
	if err = m.watch(ctx, thread, r); err != nil {
		return nil, err
	}
	return Request{ID: in.Request, State: "open", Options: options}, nil
}
