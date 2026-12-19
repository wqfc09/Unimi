package sync

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/wqfc09/unimi/core/contract/event"
)

// SnapshotPresence is the node-authored observation that a provider holds a
// logical Snapshot. It is a fact, not an authorization grant or a global
// location directory.
type SnapshotPresence struct {
	Workspace    string
	Snapshot     string
	SourceNode   string
	Provider     string
	ArtifactRef  string
	Revision     string
	DigestSHA256 string
	SizeBytes    int64
	ObservedAt   time.Time
	ExpiresAt    *time.Time
}

// SnapshotPresenceFor returns locally cached node observations. Expiry is
// deliberately left visible to callers; a cache hit is not authorization or
// proof that the provider is currently reachable.
func SnapshotPresenceFor(ctx context.Context, db *sql.DB, workspace, snapshot string) ([]SnapshotPresence, error) {
	if db == nil || workspace == "" || snapshot == "" {
		return nil, errors.New("presence lookup needs database, workspace and snapshot")
	}
	rows, err := db.QueryContext(ctx, `SELECT source_node,provider,artifact_ref,revision,digest_sha256,size_bytes,observed_at,expires_at FROM sync_snapshot_presence WHERE workspace=? AND snapshot=? ORDER BY observed_at DESC`, workspace, snapshot)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []SnapshotPresence
	for rows.Next() {
		var p SnapshotPresence
		var observed, expires sql.NullInt64
		if err := rows.Scan(&p.SourceNode, &p.Provider, &p.ArtifactRef, &p.Revision, &p.DigestSHA256, &p.SizeBytes, &observed, &expires); err != nil {
			return nil, err
		}
		p.Workspace, p.Snapshot = workspace, snapshot
		p.ObservedAt = time.UnixMilli(observed.Int64).UTC()
		if expires.Valid {
			value := time.UnixMilli(expires.Int64).UTC()
			p.ExpiresAt = &value
		}
		result = append(result, p)
	}
	return result, rows.Err()
}

// ApplySnapshotPresenceEvent persists a verified presence fact. Signature,
// source trust, sequence and transaction atomicity are owned by Consumer;
// this function only validates the domain payload and stores the fact.
func ApplySnapshotPresenceEvent(ctx context.Context, tx *sql.Tx, item event.Event) error {
	if tx == nil || item.Node == "" || item.Resource == "" {
		return errors.New("snapshot presence needs transaction, source and resource")
	}
	var data struct {
		Workspace    string `json:"workspace"`
		Snapshot     string `json:"snapshot"`
		Provider     string `json:"provider"`
		ArtifactRef  string `json:"artifact_ref"`
		Revision     string `json:"revision"`
		DigestSHA256 string `json:"digest_sha256"`
		SizeBytes    int64  `json:"size_bytes"`
		ObservedAt   string `json:"observed_at"`
		ExpiresAt    string `json:"expires_at,omitempty"`
	}
	if item.Type != event.SnapshotPresent || !strings.HasPrefix(item.Resource, "S-") {
		return fmt.Errorf("unsupported snapshot presence event %q", item.Type)
	}
	if err := json.Unmarshal(item.Data, &data); err != nil {
		return fmt.Errorf("snapshot presence data must be valid JSON: %w", err)
	}
	if data.Workspace == "" || data.Snapshot != item.Resource || data.Provider == "" || data.ArtifactRef == "" || data.Revision == "" || len(data.DigestSHA256) != 64 || data.SizeBytes < 0 {
		return errors.New("snapshot presence fields are incomplete")
	}
	if _, err := hex.DecodeString(data.DigestSHA256); err != nil {
		return errors.New("snapshot presence digest is invalid")
	}
	observed, err := time.Parse(time.RFC3339Nano, data.ObservedAt)
	if err != nil || observed.IsZero() {
		return errors.New("snapshot presence observed_at is invalid")
	}
	var expires *time.Time
	if data.ExpiresAt != "" {
		value, parseErr := time.Parse(time.RFC3339Nano, data.ExpiresAt)
		if parseErr != nil || !value.After(observed) {
			return errors.New("snapshot presence expires_at is invalid")
		}
		expires = &value
	}
	var expiresMillis any
	if expires != nil {
		expiresMillis = expires.UnixMilli()
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO sync_snapshot_presence(workspace,snapshot,source_node,provider,artifact_ref,revision,digest_sha256,size_bytes,observed_at,expires_at) VALUES(?,?,?,?,?,?,?,?,?,?) ON CONFLICT(workspace,snapshot,source_node,provider,artifact_ref) DO UPDATE SET revision=excluded.revision,digest_sha256=excluded.digest_sha256,size_bytes=excluded.size_bytes,observed_at=excluded.observed_at,expires_at=excluded.expires_at`, data.Workspace, data.Snapshot, item.Node, data.Provider, data.ArtifactRef, data.Revision, data.DigestSHA256, data.SizeBytes, observed.UnixMilli(), expiresMillis)
	return err
}
