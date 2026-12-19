package collab

import (
	"context"
	"encoding/json"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
)

// AgentNoticeBody 只携带已核实的事件引用与状态，不接受消息正文或工具输出。
type AgentNoticeBody struct {
	EventType string `json:"event_type"`
	Ref       string `json:"ref,omitempty"`
	State     string `json:"state,omitempty"`
	Work      string `json:"work,omitempty"`
	Workspace string `json:"workspace,omitempty"`
}

// DeliverAgentNotice 只供可信组装层调用；调用方须先核验原 Work 用户与创建者关系。
// id 由源 ev_ 的 ULID 后缀映射为 msg_；事务可加入宿主传入 ctx 的既有事务。
func (m *Module) DeliverAgentNotice(ctx context.Context, id, recipient, thread string, body AgentNoticeBody) error {
	if err := requireID(id, ids.KindInboxMessage); err != nil {
		return err
	}
	kind, _, err := ids.Parse(recipient)
	if err != nil || kind != ids.KindPrincipal && kind != ids.KindThread {
		return errs.New(errs.InvalidInput, "invalid_recipient", "Agent通知收件人必须是已核验的用户或线程")
	}
	if err := requireID(thread, ids.KindThread); err != nil {
		return err
	}
	switch body.EventType {
	case event.AgentThreadChanged, event.AgentThreadCompleted, event.AgentTurnChanged, event.AgentItemAdded, event.AgentRequestOpened, event.AgentRequestResolved:
	default:
		return errs.New(errs.InvalidInput, "invalid_agent_notice_event", "Agent通知需要已声明的Agent事件类型")
	}
	encoded, err := json.Marshal(struct {
		AgentNoticeBody
		Thread string `json:"thread"`
	}{AgentNoticeBody: body, Thread: thread})
	if err != nil {
		return err
	}
	now := time.Now().UTC().UnixMilli()
	return m.store.Tx(ctx, func(tx host.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO p_inbox_message(id,to_ref,from_ref,thread_ref,kind,body,created_at) VALUES(?,?,?,?,'notice',?,?) ON CONFLICT(id) DO NOTHING`, id, recipient, thread, thread, string(encoded), now); err != nil {
			return storageError(err)
		}
		var savedRecipient, from, savedThread, savedKind, savedBody string
		if err := tx.QueryRowContext(ctx, `SELECT to_ref,from_ref,coalesce(thread_ref,''),kind,body FROM p_inbox_message WHERE id=?`, id).Scan(&savedRecipient, &from, &savedThread, &savedKind, &savedBody); err != nil {
			return storageError(err)
		}
		if savedRecipient != recipient || from != thread || savedThread != thread || savedKind != "notice" || savedBody != string(encoded) {
			return errs.New(errs.Conflict, "agent_notice_conflict", "同一源事件已绑定不同通知归属或数据")
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO p_inbox_receipt(message,recipient,delivered_at) VALUES(?,?,?) ON CONFLICT(message,recipient) DO NOTHING`, id, recipient, now)
		if err != nil {
			return storageError(err)
		}
		return nil
	})
}

func (m *Module) inboxRecipient(ctx context.Context) (string, error) {
	caller, err := m.caller(ctx)
	if err != nil {
		return "", err
	}
	if caller.Principal == "" {
		return "", errs.New(errs.PermissionDenied, "principal_required", "收件箱需要已验证用户")
	}
	if caller.AgentThread != "" {
		return caller.AgentThread, nil
	}
	return caller.Principal, nil
}
