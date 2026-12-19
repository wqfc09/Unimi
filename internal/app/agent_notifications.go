package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/core/store"
	"github.com/wqfc09/unimi/plugins/collaboration-collab"
)

// deliverAgentNotices 使用专属游标，不替其他订阅者确认全局 outbox 投递。
func deliverAgentNotices(ctx context.Context, state *store.Store, inbox *collab.Module) (count int, resultErr error) {
	const consumer = "agent:creator-inbox"
	resultErr = state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var after int64
		err := tx.QueryRowContext(ctx, `SELECT last_rowid FROM agent_notification_cursor WHERE consumer=?`, consumer).Scan(&after)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT id,type,resource,data,signature,resource_version,rowid FROM outbox
			WHERE rowid>? AND node=(SELECT id FROM res_node WHERE is_self=1 LIMIT 1)
			AND type IN (?,?,?,?,?,?) ORDER BY rowid LIMIT 100`, after, event.AgentThreadChanged, event.AgentThreadCompleted, event.AgentTurnChanged, event.AgentItemAdded, event.AgentRequestOpened, event.AgentRequestResolved)
		if err != nil {
			return err
		}
		type notice struct {
			id, kind, thread, data, signature, resourceVersion string
			rowid                                              int64
		}
		var batch []notice
		for rows.Next() {
			var item notice
			if err := rows.Scan(&item.id, &item.kind, &item.thread, &item.data, &item.signature, &item.resourceVersion, &item.rowid); err != nil {
				rows.Close()
				return err
			}
			var metadata event.SignatureMetadata
			if err := json.Unmarshal([]byte(item.signature), &metadata); err != nil || metadata.Domain != event.SignatureDomain || metadata.Algorithm != event.SignatureAlgorithm {
				rows.Close()
				return errs.New(errs.Precondition, "agent_notice_event_signature_invalid", "创建者通知事件签名元数据无效")
			}
			batch = append(batch, item)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		for _, item := range batch {
			var payload struct{ Thread, Ref, State, Note string }
			if err := json.Unmarshal([]byte(item.data), &payload); err != nil {
				return err
			}
			if kind, _, err := ids.Parse(item.id); err != nil || kind != ids.KindEvent || payload.Thread != item.thread {
				return errs.New(errs.Precondition, "agent_notice_event_invalid", "创建者通知事件归属不一致")
			}
			after = item.rowid
			if item.kind == event.AgentItemAdded {
				var kind string
				if err := tx.QueryRowContext(ctx, `SELECT i.kind FROM p_agent_item i JOIN p_agent_turn t ON t.id=i.turn WHERE i.id=? AND t.thread=?`, payload.Ref, item.thread).Scan(&kind); err != nil {
					return err
				}
				if kind == "reasoning" {
					continue
				}
			}
			var creator, workspace, principal, startWork string
			if err := tx.QueryRowContext(ctx, `SELECT coalesce(t.creator_ref,''),t.workspace,w.principal,w.id FROM p_agent_thread t JOIN work w ON w.id=t.work WHERE t.id=? AND w.workspace=t.workspace AND w.plugin='agent' AND w.name='agent.thread.start'`, item.thread).Scan(&creator, &workspace, &principal, &startWork); err != nil {
				return err
			}
			recipient := creator
			var owner, ownerWorkspace string
			kind, _, err := ids.Parse(creator)
			if err != nil {
				return errs.New(errs.Precondition, "agent_notice_creator_missing", "线程缺少可信创建者，不能推测通知收件人")
			}
			switch kind {
			case ids.KindSession:
				err = tx.QueryRowContext(ctx, `SELECT principal,coalesce(workspace,'') FROM authz_session WHERE id=?`, creator).Scan(&owner, &ownerWorkspace)
				recipient = owner
			case ids.KindThread:
				err = tx.QueryRowContext(ctx, `SELECT w.principal,t.workspace FROM p_agent_thread t JOIN work w ON w.id=t.work WHERE t.id=? AND w.workspace=t.workspace`, creator).Scan(&owner, &ownerWorkspace)
			default:
				return errs.New(errs.Precondition, "agent_notice_creator_invalid", "创建者必须是原用户 Session 或 Agent 线程")
			}
			if err != nil {
				return err
			}
			if principal == "" || owner != principal || ownerWorkspace != workspace {
				return errs.New(errs.PermissionDenied, "agent_notice_owner_mismatch", "通知与原任务用户或工作区不一致")
			}
			if item.kind == event.AgentThreadCompleted {
				payload.Ref = payload.Note
			}
			body := collab.AgentNoticeBody{EventType: item.kind, Ref: payload.Ref, State: payload.State, Work: startWork, Workspace: workspace}
			if err := inbox.DeliverAgentNotice(ctx, "msg_"+strings.TrimPrefix(item.id, "ev_"), recipient, item.thread, body); err != nil {
				return err
			}
		}
		if len(batch) > 0 {
			_, err = tx.ExecContext(ctx, `INSERT INTO agent_notification_cursor(consumer,last_rowid,updated_at) VALUES(?,?,?) ON CONFLICT(consumer) DO UPDATE SET last_rowid=excluded.last_rowid,updated_at=excluded.updated_at`, consumer, after, time.Now().UTC().UnixMilli())
		}
		count = len(batch)
		return err
	})
	return count, resultErr
}

// 通知只写收件箱，不提交新回合或唤醒已结束的 Agent。
func startAgentNotices(parent context.Context, state *store.Store, inbox *collab.Module, log *slog.Logger) func() {
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		lastFailure := ""
		for {
			count, err := deliverAgentNotices(ctx, state, inbox)
			if err != nil && ctx.Err() == nil {
				if err.Error() != lastFailure {
					log.Warn("Agent创建者通知未投递，保留游标重试", "error", err)
				}
				lastFailure = err.Error()
			} else {
				lastFailure = ""
			}
			if err == nil && count == 100 {
				continue
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return func() { cancel(); <-done }
}
