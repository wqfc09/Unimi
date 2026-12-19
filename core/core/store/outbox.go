package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/contract/ids"
)

// Emit 在当前业务事务中分配资源序号并写入 outbox；独立调用则开启事务。
// ID 和 At 为空时由本节点生成，Seq 总由数据库分配。
func (s *Store) Emit(ctx context.Context, e event.Event) error {
	if e.Resource == "" || e.Type == "" || !json.Valid(e.Data) {
		return errs.New(errs.InvalidInput, "invalid_event", "事件需要资源、类型和有效 JSON 数据")
	}
	if e.ID == "" {
		e.ID = ids.NewEvent()
	}
	if e.At.IsZero() {
		e.At = time.Now().UTC()
	}
	// SQLite stores event timestamps at millisecond precision. Normalize before
	// signing so the bytes verified after Pending round-trip are identical.
	e.At = e.At.UTC().Truncate(time.Millisecond)
	if e.Node == "" {
		e.Node = s.node
	} else if e.Node != s.node {
		return errs.New(errs.InvalidInput, "event_source_mismatch", "本地出箱事件的源节点必须是本节点")
	}
	return s.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `INSERT INTO resource_seq(resource,seq) VALUES (?,1)
			ON CONFLICT(resource) DO UPDATE SET seq=seq+1 RETURNING seq`, e.Resource).Scan(&e.Seq); err != nil {
			return err
		}
		if e.ResourceVersion == "" {
			e.ResourceVersion = strconv.FormatInt(e.Seq, 10)
		}
		var err error
		e, err = e.SignWithSigner(s.signer, s.node)
		if err != nil {
			return err
		}
		signature, err := json.Marshal(e.Signature)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO outbox(id,type,node,resource,seq,op,at,data,signature,resource_version) VALUES (?,?,?,?,?,NULLIF(?,''),?,?,?,?)`,
			e.ID, e.Type, e.Node, e.Resource, e.Seq, e.Op, e.At.UnixMilli(), string(e.Data), string(signature), e.ResourceVersion)
		return err
	})
}

// Pending 按本地追加顺序读取未投递事件，同一资源按 Seq 有序。
func (s *Store) Pending(ctx context.Context, limit int) ([]event.Event, error) {
	if limit <= 0 {
		return nil, errs.New(errs.InvalidInput, "invalid_limit", "事件批量大小必须为正数")
	}
	return s.pendingQuery(ctx, `WHERE delivered_at IS NULL`, limit)
}

func (s *Store) pendingQuery(ctx context.Context, filter string, limit int) ([]event.Event, error) {
	query := `SELECT id,type,node,resource,seq,coalesce(op,''),at,data,signature,resource_version FROM outbox ` + filter + ` ORDER BY rowid LIMIT ?`
	rows, err := s.db.QueryContext(ctx, query, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanEvents(rows)
}

func scanEvents(rows *sql.Rows) ([]event.Event, error) {
	var events []event.Event
	for rows.Next() {
		var e event.Event
		var at int64
		var data, signature string
		if err := rows.Scan(&e.ID, &e.Type, &e.Node, &e.Resource, &e.Seq, &e.Op, &at, &data, &signature, &e.ResourceVersion); err != nil {
			return nil, err
		}
		e.At = time.UnixMilli(at).UTC()
		e.Data = json.RawMessage(data)
		var metadata event.SignatureMetadata
		if err := json.Unmarshal([]byte(signature), &metadata); err != nil {
			return nil, fmt.Errorf("decode event %s signature: %w", e.ID, err)
		}
		e.Signature = &metadata
		events = append(events, e)
	}
	return events, rows.Err()
}

// DeliverPending 投递一批事件；handler 返回成功后才持久化 delivered_at。
// handler 负责所有订阅者的确认及按 ID 持久去重。崩溃发生在 handler 成功后、
// 标记完成前时会重投，消费者需将去重记录与自己的业务写入放在同一事务。
// 同一 Store 的投递调用串行；调用方在事务外驱动该方法。
func (s *Store) DeliverPending(ctx context.Context, limit int, handler func(context.Context, event.Event) error) (int, error) {
	s.delivery.Lock()
	defer s.delivery.Unlock()
	events, err := s.Pending(ctx, limit)
	if err != nil {
		return 0, err
	}
	for i, e := range events {
		if err := handler(ctx, e); err != nil {
			return i, fmt.Errorf("deliver %s: %w", e.ID, err)
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE outbox SET delivered_at=? WHERE id=? AND delivered_at IS NULL`, time.Now().UTC().UnixMilli(), e.ID); err != nil {
			return i, err
		}
	}
	return len(events), nil
}
