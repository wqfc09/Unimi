// Package feed 把持久化 outbox 投影为与协议无关的变更通知（contract/stream）。
//
// 游标是 outbox 的 rowid：单调递增，只用于续连。janitor 清理旧行后，早于
// 最小保留行的游标视为失效，消费方收到 stream.Reset 后重新读取摘要。
// 通知不含 data 字段，资源内容由消费方经操作重新读取（0076：推理内容不入库）。
package feed

import (
	"context"
	"database/sql"
	"strconv"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/stream"
)

// Feed 只读 outbox。
type Feed struct{ db *sql.DB }

// New 创建只读通知源。
func New(db *sql.DB) *Feed { return &Feed{db: db} }

// ErrCursorExpired 表示游标早于仍保留的最早通知或晚于当前位置。
var ErrCursorExpired = errs.New(errs.Precondition, "stream_cursor_expired", "事件游标已失效，请重新读取摘要")

// Head 返回当前最新位置；新订阅从这里开始。
func (f *Feed) Head(ctx context.Context) (string, error) {
	var head sql.NullInt64
	if err := f.db.QueryRowContext(ctx, `SELECT max(rowid) FROM outbox`).Scan(&head); err != nil {
		return "", err
	}
	return strconv.FormatInt(head.Int64, 10), nil
}

// After 返回游标之后的最多 limit 条通知。
func (f *Feed) After(ctx context.Context, cursor string, limit int) ([]stream.Event, error) {
	position, err := strconv.ParseInt(cursor, 10, 64)
	if err != nil || position < 0 {
		return nil, ErrCursorExpired
	}
	if limit <= 0 || limit > 500 {
		limit = 500
	}
	var low, high sql.NullInt64
	if err := f.db.QueryRowContext(ctx, `SELECT min(rowid),max(rowid) FROM outbox`).Scan(&low, &high); err != nil {
		return nil, err
	}
	if position > high.Int64 || low.Valid && position < low.Int64-1 {
		return nil, ErrCursorExpired
	}
	rows, err := f.db.QueryContext(ctx, `SELECT rowid,type,node,resource,resource_version,coalesce(op,'') FROM outbox WHERE rowid>? ORDER BY rowid LIMIT ?`, position, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]stream.Event, 0)
	for rows.Next() {
		var row int64
		var event stream.Event
		if err := rows.Scan(&row, &event.Type, &event.Node, &event.Resource, &event.ResourceVersion, &event.Op); err != nil {
			return nil, err
		}
		event.Cursor = strconv.FormatInt(row, 10)
		out = append(out, event)
	}
	return out, rows.Err()
}
