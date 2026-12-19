// Package sync reads the local facts needed by the node synchronization
// protocol. Network transport and operation dispatch stay outside this layer.
package sync

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/wqfc09/unimi/core/contract/envelope"
	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/event"
)

// Replica reads the local resource sequence, outbox and peer health tables.
// It does not mutate state, send network messages, or mark events delivered.
type Replica struct {
	db   *sql.DB
	node string
}

const (
	// ClockSkewThreshold is the default handshake warning threshold.
	ClockSkewThreshold = 30 * time.Second
	// IdleStaleAfter and LinkedStaleAfter are three missed sync periods.
	IdleStaleAfter   = 45 * time.Minute
	LinkedStaleAfter = 90 * time.Second
)

// New creates a read-only synchronization view over one Core database.
func New(db *sql.DB, node string) (*Replica, error) {
	if db == nil || node == "" {
		return nil, errs.New(errs.InvalidInput, "sync_reader_config_invalid", "同步读取器需要状态库和节点身份")
	}
	return &Replica{db: db, node: node}, nil
}

func (r *Replica) PeerResources(ctx context.Context, peer string) ([]string, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT resource_id FROM sync_peer_resource WHERE peer=? AND enabled=1 ORDER BY resource_id`, peer)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var resources []string
	for rows.Next() {
		var resource string
		if err := rows.Scan(&resource); err != nil {
			return nil, err
		}
		resources = append(resources, resource)
	}
	return resources, rows.Err()
}

// Summary returns the latest local sequence for the requested resources and
// the last observed health of configured peers. A direct local call may omit
// the optional filter; the sync.summary operation always supplies it.
func (r *Replica) Summary(ctx context.Context, requested ...[]string) (envelope.Summary, error) {
	result := envelope.Summary{Node: r.node, At: time.Now().UTC(), Versions: map[string]int64{}, PeersHealth: map[string]envelope.PeerHealth{}}
	resources := []string(nil)
	if len(requested) > 0 {
		resources = requested[0]
		if len(resources) == 0 {
			return envelope.Summary{}, errs.New(errs.InvalidInput, "sync_summary_resources_required", "同步摘要需要资源清单")
		}
	}
	query := `SELECT resource,seq FROM resource_seq`
	args := []any{}
	if len(resources) > 0 {
		placeholders := make([]string, len(resources))
		for i, resource := range resources {
			if resource == "" {
				return envelope.Summary{}, errs.New(errs.InvalidInput, "sync_summary_resource_invalid", "同步摘要资源不能为空")
			}
			placeholders[i] = "?"
			args = append(args, resource)
		}
		query += " WHERE resource IN (" + strings.Join(placeholders, ",") + ")"
	}
	query += " ORDER BY resource"
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return envelope.Summary{}, err
	}
	for rows.Next() {
		var resource string
		var seq int64
		if err := rows.Scan(&resource, &seq); err != nil {
			rows.Close()
			return envelope.Summary{}, err
		}
		result.Versions[resource] = seq
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return envelope.Summary{}, err
	}
	if err := rows.Close(); err != nil {
		return envelope.Summary{}, err
	}
	// A resource-scoped summary must not reveal the local peer topology. The
	// operation boundary always supplies resource_ids; only direct local calls
	// that intentionally omit the filter receive health information.
	if len(requested) > 0 {
		return result, nil
	}
	peers, err := r.db.QueryContext(ctx, `SELECT peer,mode,last_seen_at,stale FROM sync_peer ORDER BY peer`)
	if err != nil {
		return envelope.Summary{}, err
	}
	for peers.Next() {
		var peer, mode string
		var lastSeen sql.NullInt64
		var stale bool
		if err := peers.Scan(&peer, &mode, &lastSeen, &stale); err != nil {
			peers.Close()
			return envelope.Summary{}, err
		}
		state := mode
		if stale {
			state = "stale"
		}
		health := envelope.PeerHealth{State: state}
		if lastSeen.Valid {
			health.LastSeen = time.UnixMilli(lastSeen.Int64).UTC()
		}
		result.PeersHealth[peer] = health
	}
	if err := peers.Err(); err != nil {
		peers.Close()
		return envelope.Summary{}, err
	}
	if err := peers.Close(); err != nil {
		return envelope.Summary{}, err
	}
	return result, nil
}

// MarkPeerSeen records a locally observed message from a configured peer and
// clears its stale marker. The caller supplies the observation time from its
// own clock; no peer value is used to adjust local time.
func (r *Replica) MarkPeerSeen(ctx context.Context, peer string, at time.Time) error {
	return withReplicaTx(r.db, ctx, func(tx *sql.Tx) error { return r.MarkPeerSeenTx(ctx, tx, peer, at) })
}

// MarkPeerSeenTx updates peer health in the caller's projection transaction.
// This keeps the observation and metadata projection atomic.
func (r *Replica) MarkPeerSeenTx(ctx context.Context, tx *sql.Tx, peer string, at time.Time) error {
	if tx == nil {
		return errs.New(errs.InvalidInput, "sync_transaction_required", "同步节点状态需要投影事务")
	}
	if peer == "" {
		return errs.New(errs.InvalidInput, "sync_peer_invalid", "同步节点不能为空")
	}
	if at.IsZero() {
		at = time.Now().UTC()
	} else {
		at = at.UTC()
	}
	result, err := tx.ExecContext(ctx, `UPDATE sync_peer SET last_seen_at=?,stale=0 WHERE peer=?`, at.UnixMilli(), peer)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return errs.New(errs.NotFound, "sync_peer_not_configured", "同步节点尚未配置").With("peer", peer)
	}
	return nil
}

func withReplicaTx(db *sql.DB, ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// MarkSummarySeen records a received sync.summary from a configured peer.
// The local observation time is written to both health timestamps; the peer's
// advertised clock is never used for expiry decisions.
func (r *Replica) MarkSummarySeen(ctx context.Context, peer string, at time.Time) error {
	if peer == "" {
		return errs.New(errs.InvalidInput, "sync_peer_invalid", "同步节点不能为空")
	}
	if at.IsZero() {
		at = time.Now().UTC()
	} else {
		at = at.UTC()
	}
	result, err := r.db.ExecContext(ctx, `UPDATE sync_peer SET last_summary_at=?,last_seen_at=?,stale=0 WHERE peer=?`, at.UnixMilli(), at.UnixMilli(), peer)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return errs.New(errs.NotFound, "sync_peer_not_configured", "同步节点尚未配置").With("peer", peer)
	}
	return nil
}

// RecordClockCheck 保存握手或每日检查得到的节点时钟偏差与本地检查时间。
func (r *Replica) RecordClockCheck(ctx context.Context, peer string, skew time.Duration, checkedAt time.Time) error {
	if peer == "" {
		return errs.New(errs.InvalidInput, "sync_peer_invalid", "同步节点不能为空")
	}
	if checkedAt.IsZero() {
		checkedAt = time.Now().UTC()
	} else {
		checkedAt = checkedAt.UTC()
	}
	result, err := r.db.ExecContext(ctx, `UPDATE res_node SET clock_skew_ms=?,clock_checked_at=? WHERE id=?`, skew.Milliseconds(), checkedAt.UnixMilli(), peer)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return errs.New(errs.NotFound, "sync_peer_not_found", "同步节点未登记").With("peer", peer)
	}
	return nil
}

// ClockSkewWarning reports whether a peer's handshake clock offset is beyond
// the threshold. Core only warns and asks each node to use its own time source;
// it never adjusts the system clock from a peer's value.
func ClockSkewWarning(skew time.Duration) bool {
	if skew < 0 {
		skew = -skew
	}
	return skew > ClockSkewThreshold
}

// RefreshStale recalculates the local stale marker from the last received
// message and each peer's cadence. A missing last_seen is immediately stale.
// It returns the number of rows whose marker changed.
func (r *Replica) RefreshStale(ctx context.Context, now time.Time) (int, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	rows, err := r.db.QueryContext(ctx, `SELECT peer,mode,last_seen_at,stale FROM sync_peer ORDER BY peer`)
	if err != nil {
		return 0, err
	}
	type peerState struct {
		peer     string
		mode     string
		lastSeen sql.NullInt64
		stale    bool
	}
	var peers []peerState
	for rows.Next() {
		var peer, mode string
		var lastSeen sql.NullInt64
		var stale bool
		if err := rows.Scan(&peer, &mode, &lastSeen, &stale); err != nil {
			rows.Close()
			return 0, err
		}
		peers = append(peers, peerState{peer: peer, mode: mode, lastSeen: lastSeen, stale: stale})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	changed := 0
	for _, item := range peers {
		peer, mode, lastSeen, stale := item.peer, item.mode, item.lastSeen, item.stale
		cadence, ok := staleAfter(mode)
		if !ok {
			return changed, errs.New(errs.InvalidInput, "sync_peer_mode_invalid", "同步节点模式无效").With("peer", peer)
		}
		want := !lastSeen.Valid || !now.Before(time.UnixMilli(lastSeen.Int64).Add(cadence))
		if want == stale {
			continue
		}
		result, err := r.db.ExecContext(ctx, `UPDATE sync_peer SET stale=? WHERE peer=?`, want, peer)
		if err != nil {
			return changed, err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return changed, err
		}
		changed += int(count)
	}
	return changed, nil
}

func staleAfter(mode string) (time.Duration, bool) {
	switch mode {
	case "idle":
		return IdleStaleAfter, true
	case "linked":
		return LinkedStaleAfter, true
	default:
		return 0, false
	}
}

// Pull returns at most limit events newer than each requested resource's
// sequence. Events remain in the outbox until the delivery owner marks them,
// so this read path is safe to retry after a transport failure.
func (r *Replica) Pull(ctx context.Context, request envelope.Pull, limit int) ([]event.Event, error) {
	if limit <= 0 {
		return nil, errs.New(errs.InvalidInput, "sync_pull_limit_invalid", "同步补拉数量必须为正数")
	}
	if len(request.ResourceIDs) == 0 {
		return nil, errs.New(errs.InvalidInput, "sync_pull_resources_required", "同步补拉需要资源清单")
	}
	seen := map[string]struct{}{}
	result := make([]event.Event, 0, min(limit, len(request.ResourceIDs)))
	for _, resource := range request.ResourceIDs {
		if resource == "" {
			return nil, errs.New(errs.InvalidInput, "sync_pull_resource_invalid", "同步补拉资源不能为空")
		}
		if _, exists := seen[resource]; exists {
			continue
		}
		if since := request.Since[resource]; since < 0 {
			return nil, errs.New(errs.InvalidInput, "sync_pull_sequence_invalid", "同步补拉序号不能为负数").With("resource", resource)
		}
		seen[resource] = struct{}{}
		remaining := limit - len(result)
		if remaining <= 0 {
			break
		}
		rows, err := r.db.QueryContext(ctx, `SELECT id,type,node,resource,seq,coalesce(op,''),at,data,signature,resource_version FROM outbox WHERE node=? AND resource=? AND seq>? ORDER BY seq LIMIT ?`, r.node, resource, request.Since[resource], remaining)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var item event.Event
			var at int64
			var data, signature string
			if err := rows.Scan(&item.ID, &item.Type, &item.Node, &item.Resource, &item.Seq, &item.Op, &at, &data, &signature, &item.ResourceVersion); err != nil {
				rows.Close()
				return nil, err
			}
			item.At = time.UnixMilli(at).UTC()
			item.Data = []byte(data)
			var metadata event.SignatureMetadata
			if err := json.Unmarshal([]byte(signature), &metadata); err != nil {
				rows.Close()
				return nil, fmt.Errorf("decode event %s signature: %w", item.ID, err)
			}
			item.Signature = &metadata
			result = append(result, item)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}
	return result, nil
}

// NeedsResync reports whether the requested sequence predates the locally
// retained outbox. It does not read or synthesize resource state; callers must
// issue envelope.Resync to the resource-specific state reader when true.
func (r *Replica) NeedsResync(ctx context.Context, resourceID string, since int64) (bool, error) {
	if resourceID == "" {
		return false, errs.New(errs.InvalidInput, "sync_resync_resource_required", "完整重同步需要资源标识")
	}
	if since < 0 {
		return false, errs.New(errs.InvalidInput, "sync_resync_sequence_invalid", "完整重同步序号不能为负数")
	}
	var latest int64
	if err := r.db.QueryRowContext(ctx, `SELECT seq FROM resource_seq WHERE resource=?`, resourceID).Scan(&latest); err != nil {
		if err == sql.ErrNoRows {
			return false, errs.New(errs.NotFound, "sync_resource_not_found", "资源尚未登记").With("resource", resourceID)
		}
		return false, err
	}
	var first sql.NullInt64
	if err := r.db.QueryRowContext(ctx, `SELECT min(seq) FROM outbox WHERE node=? AND resource=?`, r.node, resourceID).Scan(&first); err != nil {
		return false, err
	}
	if since >= latest {
		return false, nil
	}
	return !first.Valid || first.Int64 > since+1, nil
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
