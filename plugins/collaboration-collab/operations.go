package collab

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
)

// SendInput 创建只面向当前用户的决策请求。
type SendInput struct {
	To   string         `json:"to,omitempty"`
	Body map[string]any `json:"body"`
}

// SendOutput 返回新建的决策请求。
type SendOutput struct {
	Message InboxMessage `json:"message"`
}

// ListInput 控制当前调用者收件箱的分页与已处理项目。
type ListInput struct {
	Limit            int    `json:"limit,omitempty" default:"50" min:"1" max:"200"`
	Before           string `json:"before,omitempty"`
	IncludeProcessed bool   `json:"include_processed,omitempty"`
}

// ListOutput 返回按消息 ID 倒序排列的一页收件箱项目。
type ListOutput struct {
	Messages   []InboxMessage `json:"messages"`
	HasMore    bool           `json:"has_more"`
	NextCursor string         `json:"next_cursor,omitempty"`
}

// AckInput 标记当前调用者的一条消息已处理。
type AckInput struct {
	Message string `json:"message"`
}

// AckOutput 返回首次写入的处理时间；重复确认保持同一时间。
type AckOutput struct {
	Message     string `json:"message"`
	ProcessedAt int64  `json:"processed_at"`
}

// InboxMessage 是消息与当前调用者回执的只读投影。
type InboxMessage struct {
	ID          string         `json:"id"`
	ToRef       string         `json:"to_ref"`
	FromRef     string         `json:"from_ref"`
	ThreadRef   *string        `json:"thread_ref"`
	Kind        string         `json:"kind"`
	Body        map[string]any `json:"body"`
	CreatedAt   int64          `json:"created_at"`
	DeliveredAt *int64         `json:"delivered_at"`
	ReadAt      *int64         `json:"read_at"`
	ProcessedAt *int64         `json:"processed_at"`
}

func (m *Module) send(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
	caller, err := m.caller(ctx)
	if err != nil {
		return nil, err
	}
	principal := caller.Principal
	var thread *string
	if caller.AgentThread != "" {
		thread = &caller.AgentThread
	}
	in := args.(SendInput)
	to := in.To
	if to == "" {
		to = principal
	} else {
		kind, _, parseErr := ids.Parse(to)
		if parseErr != nil || kind != ids.KindPrincipal {
			return nil, errs.New(errs.InvalidInput, "invalid_recipient", "收件人必须是合法的 prn_ 用户 ID")
		}
		if to != principal {
			return nil, errs.New(errs.Precondition, "recipient_relation_required", "当前阶段没有跨用户收件关系或委托，收件人只能是当前用户")
		}
	}
	if len(in.Body) == 0 {
		return nil, errs.New(errs.InvalidInput, "decision_body_required", "决策请求 body 必须是非空 JSON 对象")
	}
	body, err := json.Marshal(in.Body)
	if err != nil {
		return nil, errs.Wrap(err, errs.InvalidInput, "invalid_decision_body", "决策请求 body 无法编码为 JSON")
	}
	now := time.Now().UTC().UnixMilli()
	messageID := string(ids.NewInboxMessage())
	var result InboxMessage
	if err := m.store.Tx(ctx, func(tx host.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO p_inbox_message(id,to_ref,from_ref,thread_ref,kind,body,created_at) VALUES(?,?,?,?,'decision_request',?,?)`, messageID, to, principal, thread, string(body), now); err != nil {
			return storageError(err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO p_inbox_receipt(message,recipient) VALUES(?,?)`, messageID, to); err != nil {
			return storageError(err)
		}
		result = InboxMessage{ID: messageID, ToRef: to, FromRef: principal, ThreadRef: thread, Kind: "decision_request", Body: in.Body, CreatedAt: now}
		return nil
	}); err != nil {
		return nil, err
	}
	return SendOutput{Message: result}, nil
}

func (m *Module) list(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
	recipient, err := m.inboxRecipient(ctx)
	if err != nil {
		return nil, err
	}
	in := args.(ListInput)
	if in.Before != "" {
		kind, _, parseErr := ids.Parse(in.Before)
		if parseErr != nil || kind != ids.KindInboxMessage {
			return nil, errs.New(errs.InvalidInput, "invalid_inbox_cursor", "分页游标必须是合法的 msg_ 消息 ID")
		}
	}
	query := `SELECT m.id,m.to_ref,m.from_ref,m.thread_ref,m.kind,m.body,m.created_at,r.delivered_at,r.read_at,r.processed_at
		FROM p_inbox_receipt r JOIN p_inbox_message m ON m.id=r.message
		WHERE r.recipient=? AND (?='' OR m.id<?) AND (?=1 OR r.processed_at IS NULL)
		ORDER BY m.id DESC LIMIT ?`
	rows, err := m.store.DB().QueryContext(ctx, query, recipient, in.Before, in.Before, in.IncludeProcessed, in.Limit+1)
	if err != nil {
		return nil, storageError(err)
	}
	defer rows.Close()
	messages := make([]InboxMessage, 0, in.Limit+1)
	for rows.Next() {
		item, err := scanInboxMessage(rows)
		if err != nil {
			return nil, storageError(err)
		}
		messages = append(messages, item)
	}
	if err := rows.Err(); err != nil {
		return nil, storageError(err)
	}
	output := ListOutput{Messages: messages}
	if len(output.Messages) > in.Limit {
		output.Messages = output.Messages[:in.Limit]
		output.HasMore = true
		output.NextCursor = output.Messages[len(output.Messages)-1].ID
	}
	return output, nil
}

func (m *Module) ack(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
	recipient, err := m.inboxRecipient(ctx)
	if err != nil {
		return nil, err
	}
	in := args.(AckInput)
	kind, _, parseErr := ids.Parse(in.Message)
	if parseErr != nil || kind != ids.KindInboxMessage {
		return nil, errs.New(errs.InvalidInput, "invalid_message_id", "message 必须是合法的 msg_ 消息 ID")
	}
	var processedAt int64
	err = m.store.Tx(ctx, func(tx host.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE p_inbox_receipt SET processed_at=coalesce(processed_at,?) WHERE message=? AND recipient=?`, time.Now().UTC().UnixMilli(), in.Message, recipient); err != nil {
			return storageError(err)
		}
		if err := tx.QueryRowContext(ctx, `SELECT processed_at FROM p_inbox_receipt WHERE message=? AND recipient=?`, in.Message, recipient).Scan(&processedAt); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return errs.New(errs.NotFound, "inbox_message_not_found", "当前调用者收件箱中没有这条消息")
			}
			return storageError(err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return AckOutput{Message: in.Message, ProcessedAt: processedAt}, nil
}

func scanInboxMessage(row *sql.Rows) (InboxMessage, error) {
	var item InboxMessage
	var thread sql.NullString
	var body string
	var delivered, read, processed sql.NullInt64
	if err := row.Scan(&item.ID, &item.ToRef, &item.FromRef, &thread, &item.Kind, &body, &item.CreatedAt, &delivered, &read, &processed); err != nil {
		return InboxMessage{}, err
	}
	if thread.Valid {
		item.ThreadRef = &thread.String
	}
	decoder := json.NewDecoder(strings.NewReader(body))
	decoder.UseNumber()
	if err := decoder.Decode(&item.Body); err != nil {
		return InboxMessage{}, err
	}
	if item.Body == nil {
		return InboxMessage{}, errors.New("inbox body is not a JSON object")
	}
	if delivered.Valid {
		value := delivered.Int64
		item.DeliveredAt = &value
	}
	if read.Valid {
		value := read.Int64
		item.ReadAt = &value
	}
	if processed.Valid {
		value := processed.Int64
		item.ProcessedAt = &value
	}
	return item, nil
}

func storageError(err error) error {
	return errs.Wrap(err, errs.Internal, "inbox_storage_failed", "收件箱数据库操作失败")
}
