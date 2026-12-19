package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/wqfc09/unimi/core/contract/event"
)

// ApplyIncomingEvent durably records one verified remote event, applies its
// resource projection, and advances received_seq/applied_seq atomically.
// The event must be the next sequence for the (consumer, source, resource)
// cursor; continuity and signature checks belong to the sync receiver.
func (s *Store) ApplyIncomingEvent(ctx context.Context, consumer string, e event.Event, apply func(context.Context, *sql.Tx, event.Event) error) error {
	if consumer == "" || e.ID == "" || e.Type == "" || e.Node == "" || e.Resource == "" || e.Seq < 1 || e.At.IsZero() || e.Signature == nil {
		return errors.New("consumer, signed source event and apply callback are required")
	}
	if apply == nil {
		return errors.New("apply callback is required")
	}
	if !json.Valid(e.Data) {
		return errors.New("event data is not valid JSON")
	}
	return s.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := ensureNext(ctx, tx, consumer, e.Node, e.Resource, e.Seq); err != nil {
			return err
		}
		signature, err := json.Marshal(e.Signature)
		if err != nil {
			return err
		}
		at := e.At.UTC()
		if _, err := tx.ExecContext(ctx, `INSERT INTO outbox(id,type,node,resource,seq,op,at,data,signature,resource_version,delivered_at)
			VALUES(?,?,?,?,?,NULLIF(?,''),?,?,?,?,NULL) ON CONFLICT(id) DO NOTHING`, e.ID, e.Type, e.Node, e.Resource, e.Seq, e.Op, at.UnixMilli(), string(e.Data), string(signature), e.ResourceVersion); err != nil {
			return fmt.Errorf("persist incoming event: %w", err)
		}
		var storedType, storedNode, storedResource, storedOp, storedData, storedSignature, storedVersion string
		var storedSeq, storedAt int64
		if err := tx.QueryRowContext(ctx, `SELECT type,node,resource,coalesce(op,''),seq,at,data,signature,resource_version FROM outbox WHERE id=?`, e.ID).Scan(&storedType, &storedNode, &storedResource, &storedOp, &storedSeq, &storedAt, &storedData, &storedSignature, &storedVersion); err != nil {
			return err
		}
		if storedType != e.Type || storedNode != e.Node || storedResource != e.Resource || storedOp != string(e.Op) || storedSeq != e.Seq || storedAt != at.UnixMilli() || storedData != string(e.Data) || storedSignature != string(signature) || storedVersion != e.ResourceVersion {
			return errors.New("incoming event ID conflicts with a different event")
		}
		if err := apply(ctx, tx, e); err != nil {
			return err
		}
		return setBoth(ctx, tx, consumer, e.Node, e.Resource, e.Seq)
	})
}

// ApplyPendingIncomingEvent retries the projection for an event that was
// durably received before the previous process stopped. It advances only
// applied_seq; the received cursor remains unchanged.
func (s *Store) ApplyPendingIncomingEvent(ctx context.Context, consumer string, e event.Event, apply func(context.Context, *sql.Tx, event.Event) error) error {
	if consumer == "" || e.ID == "" || e.Type == "" || e.Node == "" || e.Resource == "" || e.Seq < 1 || e.At.IsZero() || e.Signature == nil || apply == nil {
		return errors.New("consumer, event and apply callback are required")
	}
	expectedSignature, err := json.Marshal(e.Signature)
	if err != nil {
		return err
	}
	return s.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var received, applied int64
		if err := tx.QueryRowContext(ctx, `SELECT received_seq,applied_seq FROM consumer_cursor WHERE consumer=? AND source_node=? AND resource_id=?`, consumer, e.Node, e.Resource).Scan(&received, &applied); err != nil {
			return err
		}
		if e.Seq <= applied {
			return nil
		}
		if e.Seq != applied+1 || e.Seq > received {
			return fmt.Errorf("pending event sequence %d cannot advance received=%d applied=%d", e.Seq, received, applied)
		}
		var stored event.Event
		var at int64
		var data, signature string
		if err := tx.QueryRowContext(ctx, `SELECT id,type,node,resource,seq,coalesce(op,''),at,data,signature,resource_version FROM outbox WHERE node=? AND resource=? AND seq=?`, e.Node, e.Resource, e.Seq).Scan(&stored.ID, &stored.Type, &stored.Node, &stored.Resource, &stored.Seq, &stored.Op, &at, &data, &signature, &stored.ResourceVersion); err != nil {
			return err
		}
		stored.At = time.UnixMilli(at).UTC()
		stored.Data = json.RawMessage(data)
		var metadata event.SignatureMetadata
		if err := json.Unmarshal([]byte(signature), &metadata); err != nil {
			return err
		}
		stored.Signature = &metadata
		if stored.ID != e.ID || stored.Type != e.Type || stored.Node != e.Node || stored.Resource != e.Resource || stored.Seq != e.Seq || stored.Op != e.Op || !stored.At.Equal(e.At.UTC()) || string(stored.Data) != string(e.Data) || stored.ResourceVersion != e.ResourceVersion || signature != string(expectedSignature) {
			return errors.New("pending event payload conflicts with persisted event")
		}
		if err := apply(ctx, tx, stored); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE consumer_cursor SET applied_seq=?,updated_at=? WHERE consumer=? AND source_node=? AND resource_id=?`, e.Seq, time.Now().UTC().UnixMilli(), consumer, e.Node, e.Resource)
		return err
	})
}
