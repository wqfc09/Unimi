package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
)

type ItemListInput struct {
	Thread string `json:"thread"`
	Limit  int    `json:"limit,omitempty"`
	Cursor string `json:"cursor,omitempty"`
	// Verbose 返回完整工具和文件变更结果；reasoning 始终过滤。
	Verbose bool `json:"verbose,omitempty"`
}

type AgentItem struct {
	ID          string          `json:"id"`
	Turn        string          `json:"turn"`
	TurnOrdinal int             `json:"turn_ordinal"`
	Ordinal     int             `json:"ordinal"`
	Kind        string          `json:"kind"`
	Status      *string         `json:"status"`
	Data        json.RawMessage `json:"data"`
	CreatedAt   int64           `json:"created_at"`
}

type ItemListOutput struct {
	Items      []AgentItem `json:"items"`
	NextCursor string      `json:"next_cursor,omitempty"`
}

func (m *Module) itemList(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
	in := args.(ItemListInput)
	limit := in.Limit
	if limit == 0 {
		limit = 50
	}
	if limit < 1 || limit > 200 {
		return nil, errs.New(errs.InvalidInput, "item_limit_invalid", "消息分页 limit 必须在 1 到 200 之间")
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	thread, err := m.get(ctx, in.Thread, true)
	if err != nil {
		return nil, err
	}
	if err = m.authorizeItemReader(ctx, thread); err != nil {
		return nil, err
	}
	if in.Cursor != "" {
		var owner string
		err = m.store.DB().QueryRowContext(ctx, `SELECT t.thread FROM p_agent_item i JOIN p_agent_turn t ON t.id=i.turn WHERE i.id=?`, in.Cursor).Scan(&owner)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && owner != thread.ID) {
			return nil, errs.New(errs.InvalidInput, "item_cursor_invalid", "分页游标必须引用当前线程中的持久消息")
		}
		if err != nil {
			return nil, storage(err)
		}
	}

	rows, err := m.store.DB().QueryContext(ctx, `SELECT i.id,i.turn,t.ordinal,i.ordinal,i.kind,i.status,i.data,i.created_at
		FROM p_agent_item i JOIN p_agent_turn t ON t.id=i.turn
		WHERE t.thread=? AND i.id>? AND i.kind<>'reasoning' ORDER BY i.id ASC LIMIT ?`, thread.ID, in.Cursor, limit+1)
	if err != nil {
		return nil, storage(err)
	}
	defer rows.Close()
	out := ItemListOutput{Items: make([]AgentItem, 0, limit)}
	for rows.Next() {
		var item AgentItem
		var status sql.NullString
		var data []byte
		if err = rows.Scan(&item.ID, &item.Turn, &item.TurnOrdinal, &item.Ordinal, &item.Kind, &status, &data, &item.CreatedAt); err != nil {
			return nil, storage(err)
		}
		if status.Valid {
			item.Status = &status.String
		}
		item.Data = append(json.RawMessage(nil), data...)
		if !in.Verbose && (item.Kind == "tool_call" || item.Kind == "command" || item.Kind == "file_change") {
			item.Data, err = filteredExecutionData(item.Data)
			if err != nil {
				return nil, err
			}
		}
		out.Items = append(out.Items, item)
	}
	if err = rows.Err(); err != nil {
		return nil, storage(err)
	}
	if len(out.Items) > limit {
		out.Items = out.Items[:limit]
		out.NextCursor = out.Items[len(out.Items)-1].ID
	}
	return out, nil
}

func filteredExecutionData(raw json.RawMessage) (json.RawMessage, error) {
	var item map[string]json.RawMessage
	if err := json.Unmarshal(raw, &item); err != nil || item == nil {
		return nil, errs.New(errs.Internal, "item_data_invalid", "持久工具或文件项不是有效的 JSON 对象")
	}
	filtered := make(map[string]json.RawMessage, 3)
	for _, key := range []string{"id", "kind"} {
		if value, ok := item[key]; ok {
			filtered[key] = append(json.RawMessage(nil), value...)
		}
	}
	if rawDetails, ok := item["data"]; ok && string(rawDetails) != "null" {
		var details map[string]json.RawMessage
		if err := json.Unmarshal(rawDetails, &details); err != nil || details == nil {
			return nil, errs.New(errs.Internal, "item_data_invalid", "持久工具或文件详情不是有效的 JSON 对象")
		}
		safe := make(map[string]json.RawMessage, 13)
		for _, key := range []string{"id", "type", "providerTurnId", "callId", "requestId", "status", "toolName", "input", "arguments", "command", "cwd", "title", "fileName", "newStr"} {
			if value, ok := details[key]; ok {
				safe[key] = append(json.RawMessage(nil), value...)
			}
		}
		encoded, err := json.Marshal(safe)
		if err != nil {
			return nil, storage(err)
		}
		filtered["data"] = encoded
	}
	encoded, err := json.Marshal(filtered)
	if err != nil {
		return nil, storage(err)
	}
	return encoded, nil
}

func (m *Module) authorizeItemReader(ctx context.Context, thread Thread) error {
	caller, err := m.h.Caller(ctx)
	if err != nil {
		return err
	}
	if err = validateCaller(caller); err != nil {
		return err
	}
	if caller.AgentThread == "" || caller.AgentThread == thread.ID {
		return nil
	}
	var creator sql.NullString
	err = m.store.DB().QueryRowContext(ctx, `SELECT creator_ref FROM p_agent_thread WHERE id=?`, thread.ID).Scan(&creator)
	if err != nil {
		return recordError(err, "thread")
	}
	if !creator.Valid || creator.String == "" || caller.AgentThread != creator.String {
		return errs.New(errs.PermissionDenied, "thread_item_access_denied", "Agent只能读取自身或由自己直接创建的线程")
	}
	if _, err = m.loadCreatorThread(ctx, caller.AgentThread, thread.Workspace); err != nil {
		return err
	}
	return nil
}
