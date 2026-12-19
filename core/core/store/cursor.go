package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Cursor 是一个消费者在一个源节点的一项资源上的连续双游标。
// received_seq 与 applied_seq 使用 SQLite/Go 整数，线上协议负责十进制字符串编码。
type Cursor struct {
	Consumer    string
	SourceNode  string
	ResourceID  string
	ReceivedSeq int64
	AppliedSeq  int64
	UpdatedAt   time.Time
}

// MarkReceived 记录已可靠持久化的连续事件序号，不推进 applied_seq。
func (s *Store) MarkReceived(ctx context.Context, consumer, sourceNode, resourceID string, seq int64) error {
	if err := validateCursorKey(consumer, sourceNode, resourceID, seq); err != nil {
		return err
	}
	return s.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		return markReceived(ctx, tx, consumer, sourceNode, resourceID, seq)
	})
}

// MarkApplied 记录资源投影已经提交的连续事件序号。
func (s *Store) MarkApplied(ctx context.Context, consumer, sourceNode, resourceID string, seq int64) error {
	if err := validateCursorKey(consumer, sourceNode, resourceID, seq); err != nil {
		return err
	}
	return s.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		return markApplied(ctx, tx, consumer, sourceNode, resourceID, seq)
	})
}

// ApplyEvent 在一个事务中执行资源投影并推进两个游标。
// 失败时投影和游标一起回滚，调用方可以用相同事件重试。
func (s *Store) ApplyEvent(ctx context.Context, consumer, sourceNode, resourceID string, seq int64, apply func(context.Context, *sql.Tx) error) error {
	if err := validateCursorKey(consumer, sourceNode, resourceID, seq); err != nil {
		return err
	}
	if apply == nil {
		return errors.New("apply callback is required")
	}
	return s.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := ensureNext(ctx, tx, consumer, sourceNode, resourceID, seq); err != nil {
			return err
		}
		if err := apply(ctx, tx); err != nil {
			return err
		}
		return setBoth(ctx, tx, consumer, sourceNode, resourceID, seq)
	})
}

// Cursor 读取一个消费者、源节点和资源的游标。
func (s *Store) Cursor(ctx context.Context, consumer, sourceNode, resourceID string) (Cursor, error) {
	if consumer == "" || sourceNode == "" || resourceID == "" {
		return Cursor{}, errors.New("consumer, source node and resource are required")
	}
	var result Cursor
	var updated int64
	err := s.db.QueryRowContext(ctx, `SELECT consumer,source_node,resource_id,received_seq,applied_seq,updated_at
		FROM consumer_cursor WHERE consumer=? AND source_node=? AND resource_id=?`, consumer, sourceNode, resourceID).
		Scan(&result.Consumer, &result.SourceNode, &result.ResourceID, &result.ReceivedSeq, &result.AppliedSeq, &updated)
	if err != nil {
		return Cursor{}, err
	}
	result.UpdatedAt = time.UnixMilli(updated).UTC()
	return result, nil
}

func validateCursorKey(consumer, sourceNode, resourceID string, seq int64) error {
	if consumer == "" || sourceNode == "" || resourceID == "" {
		return errors.New("consumer, source node and resource are required")
	}
	if seq < 1 {
		return fmt.Errorf("sequence must be positive: %d", seq)
	}
	return nil
}

func markReceived(ctx context.Context, tx *sql.Tx, consumer, sourceNode, resourceID string, seq int64) error {
	var received int64
	err := tx.QueryRowContext(ctx, `SELECT received_seq FROM consumer_cursor WHERE consumer=? AND source_node=? AND resource_id=?`, consumer, sourceNode, resourceID).Scan(&received)
	if errors.Is(err, sql.ErrNoRows) {
		if seq != 1 {
			return fmt.Errorf("event sequence %d is not the first sequence", seq)
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO consumer_cursor(consumer,source_node,resource_id,received_seq,applied_seq,updated_at) VALUES(?,?,?,?,?,?)`, consumer, sourceNode, resourceID, seq, 0, time.Now().UTC().UnixMilli())
		return err
	}
	if err != nil {
		return err
	}
	if seq <= received {
		return nil
	}
	if seq != received+1 {
		return fmt.Errorf("event sequence %d is not next after %d", seq, received)
	}
	_, err = tx.ExecContext(ctx, `UPDATE consumer_cursor SET received_seq=?,updated_at=? WHERE consumer=? AND source_node=? AND resource_id=?`, seq, time.Now().UTC().UnixMilli(), consumer, sourceNode, resourceID)
	return err
}

func markApplied(ctx context.Context, tx *sql.Tx, consumer, sourceNode, resourceID string, seq int64) error {
	var received, applied int64
	err := tx.QueryRowContext(ctx, `SELECT received_seq,applied_seq FROM consumer_cursor WHERE consumer=? AND source_node=? AND resource_id=?`, consumer, sourceNode, resourceID).Scan(&received, &applied)
	if err != nil {
		return err
	}
	if seq <= applied {
		return nil
	}
	if seq != applied+1 || seq > received {
		return fmt.Errorf("event sequence %d cannot advance applied cursor received=%d applied=%d", seq, received, applied)
	}
	_, err = tx.ExecContext(ctx, `UPDATE consumer_cursor SET applied_seq=?,updated_at=? WHERE consumer=? AND source_node=? AND resource_id=?`, seq, time.Now().UTC().UnixMilli(), consumer, sourceNode, resourceID)
	return err
}

func setBoth(ctx context.Context, tx *sql.Tx, consumer, sourceNode, resourceID string, seq int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO consumer_cursor(consumer,source_node,resource_id,received_seq,applied_seq,updated_at)
		VALUES(?,?,?,?,?,?)
		ON CONFLICT(consumer,source_node,resource_id) DO UPDATE SET
		received_seq=excluded.received_seq,applied_seq=excluded.applied_seq,updated_at=excluded.updated_at`, consumer, sourceNode, resourceID, seq, seq, time.Now().UTC().UnixMilli())
	return err
}

func ensureNext(ctx context.Context, tx *sql.Tx, consumer, sourceNode, resourceID string, seq int64) error {
	var received, applied int64
	err := tx.QueryRowContext(ctx, `SELECT received_seq,applied_seq FROM consumer_cursor
		WHERE consumer=? AND source_node=? AND resource_id=?`, consumer, sourceNode, resourceID).Scan(&received, &applied)
	if errors.Is(err, sql.ErrNoRows) {
		if seq != 1 {
			return fmt.Errorf("event sequence %d is not the first sequence", seq)
		}
		return nil
	}
	if err != nil {
		return err
	}
	if applied != received {
		return fmt.Errorf("cursor has unapplied events: received=%d applied=%d", received, applied)
	}
	if seq != received+1 {
		return fmt.Errorf("event sequence %d is not next after %d", seq, received)
	}
	return nil
}
