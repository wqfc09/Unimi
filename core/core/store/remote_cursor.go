package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/wqfc09/unimi/core/contract/event"
)

const remoteSendRetryAfter = 5 * time.Minute

// RemoteApplied is the durable sender-side acknowledgement for one peer and
// source/resource stream. It is deliberately separate from delivered_at.
func (s *Store) RemoteApplied(ctx context.Context, peer, sourceNode, resourceID string) (int64, error) {
	if peer == "" || sourceNode == "" || resourceID == "" {
		return 0, errors.New("peer, source node and resource are required")
	}
	var seq int64
	err := s.db.QueryRowContext(ctx, `SELECT applied_seq FROM sync_remote_cursor WHERE peer=? AND source_node=? AND resource_id=?`, peer, sourceNode, resourceID).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return seq, err
}

// RecordRemoteApplied persists an ACK monotonically. An ACK beyond the local
// outbox is rejected so a forged or misrouted acknowledgement cannot advance
// cleanup state.
func (s *Store) RecordRemoteApplied(ctx context.Context, peer, sourceNode, resourceID string, seq int64) error {
	if peer == "" || sourceNode == "" || resourceID == "" || seq < 1 {
		return errors.New("peer, source/resource and positive applied sequence are required")
	}
	var state string
	if err := s.db.QueryRowContext(ctx, `SELECT state FROM res_node WHERE id=?`, peer).Scan(&state); errors.Is(err, sql.ErrNoRows) || err == nil && state != "trusted" {
		return errors.New("remote ACK peer is not trusted")
	} else if err != nil {
		return err
	}
	var latest int64
	if err := s.db.QueryRowContext(ctx, `SELECT seq FROM resource_seq WHERE resource=?`, resourceID).Scan(&latest); err != nil {
		return err
	}
	if seq > latest {
		return fmt.Errorf("remote applied sequence %d exceeds local sequence %d", seq, latest)
	}
	var sent int
	if err := s.db.QueryRowContext(ctx, `SELECT 1 FROM sync_remote_sent WHERE peer=? AND source_node=? AND resource_id=? AND seq=?`, peer, sourceNode, resourceID, seq).Scan(&sent); errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("remote ACK sequence %d was not sent to peer", seq)
	} else if err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO sync_remote_cursor(peer,source_node,resource_id,applied_seq,updated_at) VALUES(?,?,?,?,?) ON CONFLICT(peer,source_node,resource_id) DO UPDATE SET applied_seq=CASE WHEN excluded.applied_seq>sync_remote_cursor.applied_seq THEN excluded.applied_seq ELSE sync_remote_cursor.applied_seq END,updated_at=excluded.updated_at`, peer, sourceNode, resourceID, seq, time.Now().UTC().UnixMilli())
	return err
}

// MarkRemoteSent claims one event before a wire write. The pending state closes
// the janitor/send race; a process crash leaves a retryable claim rather than a
// permanently delivered marker. Re-sending the same event is idempotent.
func (s *Store) MarkRemoteSent(ctx context.Context, peer, sourceNode, resourceID string, seq int64) error {
	if peer == "" || sourceNode == "" || resourceID == "" || seq < 1 {
		return errors.New("peer, source/resource and positive sequence are required")
	}
	return s.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var present int
		if err := tx.QueryRowContext(ctx, `SELECT 1 FROM outbox WHERE node=? AND resource=? AND seq=?`, sourceNode, resourceID, seq).Scan(&present); err != nil {
			return err
		}
		attempted := time.Now().UTC().UnixMilli()
		_, err := tx.ExecContext(ctx, `INSERT INTO sync_remote_sent(peer,source_node,resource_id,seq,status,attempted_at,sent_at) VALUES(?,?,?,?,?,?,NULL)
			ON CONFLICT(peer,source_node,resource_id,seq) DO UPDATE SET attempted_at=excluded.attempted_at
			WHERE sync_remote_sent.status='pending'`, peer, sourceNode, resourceID, seq, "pending", attempted)
		return err
	})
}

// ConfirmRemoteSent upgrades a pending claim after the transport write has
// returned successfully. ACK handling accepts both pending and sent claims:
// pending means the write outcome was unknown (for example a response encode
// failure), while sent is definite success.
func (s *Store) ConfirmRemoteSent(ctx context.Context, peer, sourceNode, resourceID string, seq int64) error {
	if peer == "" || sourceNode == "" || resourceID == "" || seq < 1 {
		return errors.New("peer, source/resource and positive sequence are required")
	}
	sentAt := time.Now().UTC().UnixMilli()
	_, err := s.db.ExecContext(ctx, `UPDATE sync_remote_sent SET status='sent',sent_at=? WHERE peer=? AND source_node=? AND resource_id=? AND seq=?`, sentAt, peer, sourceNode, resourceID, seq)
	return err
}

// ForgetRemoteSent removes an evidence row when the transport reports a
// definite pre-write failure. The event remains pending and can be retried.
func (s *Store) ForgetRemoteSent(ctx context.Context, peer, sourceNode, resourceID string, seq int64) error {
	if peer == "" || sourceNode == "" || resourceID == "" || seq < 1 {
		return errors.New("peer, source/resource and positive sequence are required")
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM sync_remote_sent WHERE peer=? AND source_node=? AND resource_id=? AND seq=?`, peer, sourceNode, resourceID, seq)
	return err
}

// MarkRemoteApplied is the descriptive alias used by sync senders.
func (s *Store) MarkRemoteApplied(ctx context.Context, peer, sourceNode, resourceID string, seq int64) error {
	return s.RecordRemoteApplied(ctx, peer, sourceNode, resourceID, seq)
}

// PendingForPeer returns local source events that the peer has not confirmed.
// The query does not consult outbox.delivered_at.
func (s *Store) PendingForPeer(ctx context.Context, peer string, limit int) ([]event.Event, error) {
	if peer == "" || limit <= 0 {
		return nil, errors.New("peer and positive limit are required")
	}
	retryBefore := time.Now().UTC().Add(-remoteSendRetryAfter).UnixMilli()
	rows, err := s.db.QueryContext(ctx, `SELECT o.id,o.type,o.node,o.resource,o.seq,coalesce(o.op,''),o.at,o.data,o.signature,o.resource_version
		FROM outbox o
		LEFT JOIN sync_remote_cursor c ON c.peer=? AND c.source_node=o.node AND c.resource_id=o.resource
		LEFT JOIN sync_remote_sent sent ON sent.peer=? AND sent.source_node=o.node AND sent.resource_id=o.resource AND sent.seq=o.seq
		WHERE o.node=? AND o.seq>COALESCE(c.applied_seq,0)
		  AND (sent.peer IS NULL OR (sent.status='pending' AND sent.attempted_at<=?))
		ORDER BY o.rowid LIMIT ?`, peer, peer, s.node, retryBefore, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanEvents(rows)
}
