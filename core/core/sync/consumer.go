package sync

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/wqfc09/unimi/core/contract/envelope"
	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/core/store"
)

// ApplyEventFunc updates one local resource projection inside the event
// transaction. It must not commit the supplied transaction.
type ApplyEventFunc func(context.Context, *sql.Tx, event.Event) error

type Disposition string

const (
	Applied   Disposition = "applied"
	Duplicate Disposition = "duplicate"
	Gap       Disposition = "gap"
	Pending   Disposition = "pending"
)

// ReceiveResult reports the Core decision. Ack is populated only after a
// successful application; a gap deliberately has no acknowledgement.
type ReceiveResult struct {
	Disposition Disposition
	Cursor      store.Cursor
	Ack         *envelope.AckBody
	ExpectedSeq int64
	ReceivedSeq int64
}

// Consumer is the Core 2a event receiver. It owns continuity and cursor
// decisions; resource-specific projection and resync remain callbacks.
type Consumer struct {
	state    *store.Store
	consumer string
	mu       sync.Mutex
}

// Receiver is kept as a descriptive alias for callers that use protocol
// terminology.
type Receiver = Consumer

func NewConsumer(state *store.Store, consumer string) (*Consumer, error) {
	if state == nil || consumer == "" {
		return nil, errors.New("event consumer needs state and consumer identity")
	}
	return &Consumer{state: state, consumer: consumer}, nil
}

func NewReceiver(state *store.Store, consumer string) (*Consumer, error) {
	return NewConsumer(state, consumer)
}

// Receive verifies the source signature, checks the source/resource sequence,
// and atomically persists/applies a continuous event. A jump returns Gap so
// the caller can issue sync.pull and, when necessary, sync.resync.
func (c *Consumer) Receive(ctx context.Context, e event.Event, apply ApplyEventFunc) (ReceiveResult, error) {
	if c == nil || c.state == nil || c.consumer == "" || apply == nil {
		return ReceiveResult{}, errors.New("event consumer, event and apply callback are required")
	}
	if e.ID == "" || e.Type == "" || e.Node == "" || e.Resource == "" || e.Seq < 1 || e.At.IsZero() || !json.Valid(e.Data) {
		return ReceiveResult{}, errors.New("event source, resource and non-negative sequence are required")
	}
	public, err := c.publicKey(ctx, e.Node)
	if err != nil {
		return ReceiveResult{}, err
	}
	if e.Signature == nil {
		return ReceiveResult{}, errors.New("event signature is missing")
	}
	if err := e.Verify(public); err != nil {
		return ReceiveResult{}, fmt.Errorf("verify event: %w", err)
	}

	// A single receiver may be fed by several channel read loops. Serializing
	// the small decision/apply window preserves per-resource continuity.
	c.mu.Lock()
	defer c.mu.Unlock()
	cursor, err := c.state.Cursor(ctx, c.consumer, e.Node, e.Resource)
	if errors.Is(err, sql.ErrNoRows) {
		cursor = store.Cursor{Consumer: c.consumer, SourceNode: e.Node, ResourceID: e.Resource}
	} else if err != nil {
		return ReceiveResult{}, err
	}
	if e.Seq <= cursor.AppliedSeq {
		ack := envelope.AckBody{Events: []envelope.AckEvent{{SourceNode: e.Node, ResourceID: e.Resource, AppliedSeq: cursor.AppliedSeq}}}
		return ReceiveResult{Disposition: Duplicate, Cursor: cursor, Ack: &ack}, nil
	}
	if e.Seq > cursor.ReceivedSeq+1 {
		return ReceiveResult{Disposition: Gap, Cursor: cursor, ExpectedSeq: cursor.ReceivedSeq + 1, ReceivedSeq: e.Seq}, nil
	}
	if e.Seq <= cursor.ReceivedSeq {
		if e.Seq != cursor.AppliedSeq+1 {
			return ReceiveResult{Disposition: Pending, Cursor: cursor, ExpectedSeq: cursor.AppliedSeq + 1, ReceivedSeq: e.Seq}, nil
		}
		if err := c.state.ApplyPendingIncomingEvent(ctx, c.consumer, e, apply); err != nil {
			return ReceiveResult{}, err
		}
		cursor.AppliedSeq = e.Seq
		ack := envelope.AckBody{Events: []envelope.AckEvent{{SourceNode: e.Node, ResourceID: e.Resource, AppliedSeq: e.Seq}}}
		return ReceiveResult{Disposition: Applied, Cursor: cursor, Ack: &ack}, nil
	}
	if err := c.state.ApplyIncomingEvent(ctx, c.consumer, e, apply); err != nil {
		return ReceiveResult{}, err
	}
	cursor = store.Cursor{Consumer: c.consumer, SourceNode: e.Node, ResourceID: e.Resource, ReceivedSeq: e.Seq, AppliedSeq: e.Seq}
	ack := envelope.AckBody{Events: []envelope.AckEvent{{SourceNode: e.Node, ResourceID: e.Resource, AppliedSeq: e.Seq}}}
	return ReceiveResult{Disposition: Applied, Cursor: cursor, Ack: &ack}, nil
}

func (c *Consumer) publicKey(ctx context.Context, node string) (ed25519.PublicKey, error) {
	var encoded, state string
	if err := c.state.DB().QueryRowContext(ctx, `SELECT pubkey,state FROM res_node WHERE id=?`, node).Scan(&encoded, &state); err != nil {
		return nil, err
	}
	if state != "trusted" {
		return nil, errors.New("event source node is not trusted")
	}
	raw, ok := strings.CutPrefix(encoded, "ed25519:")
	if !ok {
		return nil, errors.New("event source public key format is invalid")
	}
	decoded, err := base64.StdEncoding.Strict().DecodeString(raw)
	if err != nil || len(decoded) != ed25519.PublicKeySize {
		return nil, errors.New("event source public key format is invalid")
	}
	return ed25519.PublicKey(decoded), nil
}
