package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/roles/runtime"
)

// watch 在宿主生命周期中订阅，操作返回后的 context 取消不会丢失观察。
// 替换订阅先取消旧消费者，旧消费者在串行边界内再次检查取消状态。
func (m *Module) watch(ctx context.Context, id string, r runtime.Runtime) error {
	ref, err := m.ref(ctx, id)
	if err != nil {
		return err
	}
	var cursor string
	if err = m.store.DB().QueryRowContext(ctx, `SELECT runtime_cursor FROM p_agent_thread WHERE id=?`, id).Scan(&cursor); err != nil {
		return storage(err)
	}
	if cancel := m.watches[id]; cancel != nil {
		cancel()
	}
	subctx, cancel := context.WithCancel(m.ctx)
	ch, err := r.Events(subctx, ref, cursor)
	if err != nil {
		cancel()
		m.watchErr[id] = err
		return err
	}
	m.watches[id] = cancel
	delete(m.watchErr, id)
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer cancel()
		for {
			select {
			case <-subctx.Done():
				return
			case ev, ok := <-ch:
				if !ok {
					return
				}
				m.mu.Lock()
				if subctx.Err() != nil {
					m.mu.Unlock()
					return
				}
				var previous string
				if ev.Type != runtime.TurnDelta {
					if err := m.store.DB().QueryRowContext(subctx, `SELECT runtime_cursor FROM p_agent_thread WHERE id=?`, id).Scan(&previous); err != nil {
						m.watchErr[id] = storage(err)
						m.mu.Unlock()
						return
					}
					if previous == ev.Cursor {
						m.mu.Unlock()
						continue
					}
				}
				applyErr := m.apply(subctx, id, ref, ev)
				if applyErr == nil && ev.Type == runtime.TurnStarted && ev.Turn != nil {
					var state string
					applyErr = m.store.DB().QueryRowContext(subctx, `SELECT state FROM p_agent_turn WHERE thread=? AND runtime_id=?`, id, ev.Turn.ID).Scan(&state)
					if applyErr == nil && state == "interrupt_requested" {
						if interruptErr := r.InterruptTurn(subctx, *ev.Turn); interruptErr != nil {
							m.watchErr[id] = interruptErr
						}
					}
				}
				if applyErr == nil && ((ev.Type == runtime.ThreadUpdated && ev.State == "idle") || (ev.Type == runtime.BackgroundUpdated && ev.Pending != nil && !*ev.Pending)) {
					applyErr = m.schedule(subctx, id, r)
				}
				if applyErr != nil {
					m.watchErr[id] = applyErr
					m.mu.Unlock()
					return
				}
				m.mu.Unlock()
			}
		}
	}()
	return nil
}
func (m *Module) schedule(ctx context.Context, id string, r runtime.Runtime) error {
	t, err := m.get(ctx, id, false)
	if err != nil {
		return err
	}
	if t.BackgroundPending || (t.State != "idle" && t.State != "running") {
		return nil
	}
	if _, _, err = m.active(ctx, id); err == nil {
		return nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return storage(err)
	}
	ref, err := m.ref(ctx, id)
	if err != nil {
		return err
	}
	observed, err := r.Inspect(ctx, ref)
	if err != nil {
		return err
	}
	if !observed.Alive || observed.State != "idle" || observed.Turn != nil || observed.BackgroundPending {
		return nil
	}
	if t.State != "idle" {
		if _, err = m.store.DB().ExecContext(ctx, `UPDATE p_agent_thread SET state='idle',version=version+1 WHERE id=?`, id); err != nil {
			return storage(err)
		}
		t.State = "idle"
	}
	var queued string
	err = m.store.DB().QueryRowContext(ctx, `SELECT id FROM p_agent_turn WHERE thread=? AND state='queued' ORDER BY ordinal LIMIT 1`, id).Scan(&queued)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return storage(err)
	}
	return m.dispatch(ctx, t, queued)
}
func terminal(state string) bool {
	return state == "completed" || state == "interrupted" || state == "cancelled" || state == "failed"
}

// apply 在同一事务里投影完整事件和推进游标；片段正文与游标均不持久化。
func (m *Module) apply(ctx context.Context, id string, ref runtime.ThreadRef, ev runtime.Event) error {
	if ev.Thread != ref || ev.Cursor == "" {
		return errs.New(errs.InvalidInput, "runtime_event_invalid", "运行时事件缺少游标或属于其他线程")
	}
	if ev.Type == runtime.TurnDelta {
		if m.delta != nil {
			m.delta(ev)
		}
		return nil
	}
	if ev.Turn != nil && ev.Turn.Thread != ref {
		return errs.New(errs.InvalidInput, "runtime_event_invalid", "事件回合与线程不匹配")
	}
	at := ev.At
	if at.IsZero() {
		at = time.Now().UTC()
	}
	return m.store.Tx(ctx, func(tx host.Tx) error {
		var cursor string
		if err := tx.QueryRowContext(ctx, `SELECT runtime_cursor FROM p_agent_thread WHERE id=?`, id).Scan(&cursor); err != nil {
			return storage(err)
		}
		if cursor == ev.Cursor {
			return nil
		}
		var turn, turnState string
		if ev.Turn != nil {
			if err := tx.QueryRowContext(ctx, `SELECT id,state FROM p_agent_turn WHERE thread=? AND runtime_id=?`, id, ev.Turn.ID).Scan(&turn, &turnState); err != nil {
				return recordError(err, "event_turn")
			}
		}
		changed := false
		eventType := ""
		resource := id
		update := func(query string, args ...any) error {
			result, err := tx.ExecContext(ctx, query, args...)
			if err != nil {
				return storage(err)
			}
			n, err := result.RowsAffected()
			if err != nil {
				return storage(err)
			}
			changed = n > 0
			return nil
		}
		switch ev.Type {
		case runtime.ThreadUpdated:
			// 已终结回合的历史 running/waiting 不再改变线程当前状态。
			if terminal(turnState) && (ev.State == "running" || ev.State == "waiting") {
				break
			}
			if ev.State == "waiting" {
				var waiting int
				if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM p_agent_request WHERE thread=? AND state='open'`, id).Scan(&waiting); err != nil {
					return storage(err)
				}
				if waiting == 0 {
					break
				}
			}
			if ev.State != "idle" && ev.State != "running" && ev.State != "waiting" && ev.State != "ended" && ev.State != "broken" {
				return errs.New(errs.InvalidInput, "runtime_state_invalid", "未知的运行时线程状态")
			}
			// 后端会话结束不能代替Core完成交接和资源释放。
			if ev.State == "ended" {
				ev.State = "broken"
			}
			// 早到的 idle 历史事件不能覆盖已经登记的新回合。
			if err := update(`UPDATE p_agent_thread SET state=?,ended_at=CASE WHEN ?='ended' THEN ? ELSE ended_at END WHERE id=? AND state NOT IN ('ended','packed','broken','completing') AND state<>? AND (?<>'idle' OR NOT EXISTS(SELECT 1 FROM p_agent_turn WHERE thread=? AND state IN ('starting','running','interrupt_requested','unknown')))`, ev.State, ev.State, at.UnixMilli(), id, ev.State, ev.State, id); err != nil {
				return err
			}
			eventType = event.AgentThreadChanged
		case runtime.TurnStarted:
			if turn == "" {
				return errs.New(errs.InvalidInput, "runtime_event_invalid", "回合开始事件缺少回合")
			}
			if !terminal(turnState) {
				if err := update(`UPDATE p_agent_turn SET state=CASE WHEN state='interrupt_requested' THEN state ELSE 'running' END,started_at=coalesce(started_at,?) WHERE id=? AND started_at IS NULL`, at.UnixMilli(), turn); err != nil {
					return err
				}
			}
			eventType = event.AgentTurnChanged
			resource = turn
		case runtime.TurnTerminal:
			if turn == "" || !terminal(ev.State) {
				return errs.New(errs.InvalidInput, "runtime_terminal_invalid", "终结事件缺少回合或有效终态")
			}
			var kind, message any
			var retry any
			if ev.Failure != nil {
				kind = ev.Failure.Kind
				message = ev.Failure.Message
				if ev.Failure.ResetAt != nil {
					retry = ev.Failure.ResetAt.UnixMilli()
				}
			}
			if !terminal(turnState) {
				if err := update(`UPDATE p_agent_turn SET state=?,failure_kind=?,failure_msg=?,retry_at=?,ended_at=? WHERE id=?`, ev.State, kind, message, retry, at.UnixMilli(), turn); err != nil {
					return err
				}
			}
			eventType = event.AgentTurnChanged
			resource = turn
		case runtime.TurnItem:
			if turn == "" || ev.Item == nil || ev.Item.ID == "" {
				return errs.New(errs.InvalidInput, "runtime_item_invalid", "完整项缺少回合或原始 ID")
			}
			if len(ev.Item.Data) > 0 && !json.Valid(ev.Item.Data) {
				return errs.New(errs.InvalidInput, "runtime_item_invalid", "运行时项包含无效 JSON")
			}
			kind := ev.Item.Kind
			if kind == "message" {
				kind = "assistant_message"
			}
			switch kind {
			case "assistant_message", "reasoning", "tool_call", "command", "file_change", "plan":
			default:
				return errs.New(errs.InvalidInput, "runtime_item_invalid", "未知的运行时项类型")
			}
			var item string
			err := tx.QueryRowContext(ctx, `SELECT id FROM p_agent_item WHERE turn=? AND native_id=?`, turn, ev.Item.ID).Scan(&item)
			if errors.Is(err, sql.ErrNoRows) {
				item = newID("itm_")
				if err = update(`INSERT INTO p_agent_item(id,turn,ordinal,kind,status,data,created_at,native_id) SELECT ?,?,coalesce(max(ordinal),0)+1,?,'done',?,?,? FROM p_agent_item WHERE turn=?`, item, turn, kind, encode(ev.Item), at.UnixMilli(), ev.Item.ID, turn); err != nil {
					return err
				}
			} else if err != nil {
				return storage(err)
			} else {
				if err = update(`UPDATE p_agent_item SET kind=?,data=? WHERE id=? AND (kind<>? OR data<>?)`, kind, encode(ev.Item), item, kind, encode(ev.Item)); err != nil {
					return err
				}
			}
			eventType = event.AgentItemAdded
			resource = item
		case runtime.RequestOpened, runtime.RequestResolved:
			if ev.Request == nil || ev.Request.Ref.ID == "" || ev.Request.Ref.Thread != ref {
				return errs.New(errs.InvalidInput, "runtime_request_invalid", "请求缺少原始 ID 或线程归属不符")
			}
			req := ev.Request
			var reqID string
			err := tx.QueryRowContext(ctx, `SELECT id FROM p_agent_request WHERE thread=? AND native_request_id=?`, id, req.Ref.ID).Scan(&reqID)
			if ev.Type == runtime.RequestOpened {
				if req.Kind != "approval" && req.Kind != "question" {
					return errs.New(errs.InvalidInput, "runtime_request_invalid", "未知的运行时请求类型")
				}
				if errors.Is(err, sql.ErrNoRows) {
					reqID = newID("req_")
					var turnArg any
					if turn != "" {
						turnArg = turn
					}
					if err = update(`INSERT INTO p_agent_request(id,thread,turn,kind,native_request_id,title,options,state,opened_at) VALUES(?,?,?,?,?,?,?,'open',?)`, reqID, id, turnArg, req.Kind, req.Ref.ID, req.Prompt, encode(req.Options), at.UnixMilli()); err != nil {
						return err
					}
				} else if err != nil {
					return storage(err)
				}
				eventType = event.AgentRequestOpened
			} else {
				if err != nil {
					return recordError(err, "request")
				}
				if err = update(`UPDATE p_agent_request SET state='resolved',resolved_at=? WHERE id=? AND state IN ('open','not_resumable')`, at.UnixMilli(), reqID); err != nil {
					return err
				}
				eventType = event.AgentRequestResolved
			}
			resource = reqID
		case runtime.BackgroundUpdated:
			if ev.Pending == nil {
				return errs.New(errs.InvalidInput, "runtime_event_invalid", "后台事件缺少 pending")
			}
			if err := update(`UPDATE p_agent_thread SET background_pending=? WHERE id=? AND background_pending<>?`, *ev.Pending, id, *ev.Pending); err != nil {
				return err
			}
			eventType = event.AgentThreadChanged
		case runtime.UsageReported:
			if turn == "" || ev.Usage == nil {
				return errs.New(errs.InvalidInput, "runtime_usage_invalid", "用量事件缺少回合或用量")
			}
			u := ev.Usage
			if err := update(`UPDATE p_agent_turn SET served_model=?,tokens_in=?,tokens_out=? WHERE id=? AND (served_model IS NOT ? OR tokens_in IS NOT ? OR tokens_out IS NOT ?)`, u.Model, u.InputTokens, u.OutputTokens, turn, u.Model, u.InputTokens, u.OutputTokens); err != nil {
				return err
			}
			eventType = event.AgentTurnChanged
			resource = turn
		default:
			return errs.New(errs.InvalidInput, "runtime_event_unknown", "未知的运行时统一事件")
		}
		if _, err := tx.ExecContext(ctx, `UPDATE p_agent_thread SET runtime_cursor=?,version=version+? WHERE id=?`, ev.Cursor, boolInt(changed), id); err != nil {
			return storage(err)
		}
		if changed {
			var seq int64
			if err := tx.QueryRowContext(ctx, `SELECT version FROM p_agent_thread WHERE id=?`, id).Scan(&seq); err != nil {
				return storage(err)
			}
			return tx.Emit(ctx, event.Event{ID: ids.NewEvent(), Type: eventType, At: at, Resource: id, Seq: seq, Data: []byte(encode(map[string]any{"thread": id, "ref": resource, "state": ev.State}))})
		}
		return nil
	})
}
func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}
