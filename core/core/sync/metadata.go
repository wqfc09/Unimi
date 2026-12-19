package sync

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strings"

	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/contract/ids"
)

var metadataPathName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9-]*$`)

// ApplyMetadataEvent projects the small node/workspace metadata subset used by
// the first synchronization slice. It deliberately does not copy file bytes,
// snapshots, candidates, or any other resource payload.
func ApplyMetadataEvent(ctx context.Context, tx *sql.Tx, item event.Event) error {
	if tx == nil || item.Node == "" || item.Resource == "" {
		return errors.New("metadata projection needs a transaction, source node and resource")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(item.Data, &fields); err != nil || fields == nil {
		return errors.New("metadata event data must be a JSON object")
	}
	if !strings.HasPrefix(item.Resource, "node_") && !strings.HasPrefix(item.Resource, "ws_") {
		return errors.New("metadata event resource is not adapted")
	}
	if err := advanceResourceVersion(ctx, tx, item.Node, item.Resource, item.ResourceVersion); err != nil {
		return err
	}
	switch item.Type {
	case event.NodeStateChanged:
		if item.Resource != item.Node {
			// A node's trust/state revocation is an authority event emitted by
			// the actor node. It is consumed as a protected no-op on replicas;
			// the receiver's own trust table remains authoritative.
			if protectedNodeFieldsOnly(fields, item.Resource) {
				return nil
			}
			return errors.New("node metadata resource must match event source")
		}
		return applyNodeMetadata(ctx, tx, item.Resource, fields)
	case event.WorkspaceUpdated:
		return applyWorkspaceMetadata(ctx, tx, item, fields)
	default:
		// Supported node/workspace streams may contain domain events whose full
		// payload adapter is deferred (snapshot/candidate/etc.). Consume those
		// signed sequence entries as a no-op so one unsupported event cannot
		// permanently block later metadata updates on the same resource.
		if strings.HasPrefix(item.Resource, "node_") || strings.HasPrefix(item.Resource, "ws_") {
			return nil
		}
		return fmt.Errorf("metadata projection does not handle event type %q", item.Type)
	}
}

// ApplyEvent dispatches the small set of projections currently replicated by
// Core. Snapshot presence is a node-authored fact; all other adapted metadata
// keeps the existing node/workspace projection behavior.
func ApplyEvent(ctx context.Context, tx *sql.Tx, item event.Event) error {
	if item.Type == event.SnapshotPresent {
		return ApplySnapshotPresenceEvent(ctx, tx, item)
	}
	return ApplyMetadataEvent(ctx, tx, item)
}

func advanceResourceVersion(ctx context.Context, tx *sql.Tx, sourceNode, resource, raw string) error {
	if strings.TrimSpace(raw) == "" {
		return errors.New("metadata event resource_version is required")
	}
	if raw[0] == '-' {
		return errors.New("metadata event resource_version must be non-negative")
	}
	candidate, ok := new(big.Int).SetString(raw, 10)
	if !ok || candidate.Sign() < 0 || candidate.String() != raw {
		return errors.New("metadata event resource_version must be a canonical decimal string")
	}
	var previous string
	err := tx.QueryRowContext(ctx, `SELECT resource_version FROM sync_resource_version WHERE source_node=? AND resource_id=?`, sourceNode, resource).Scan(&previous)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil {
		old, valid := new(big.Int).SetString(previous, 10)
		if !valid || candidate.Cmp(old) < 0 {
			return fmt.Errorf("metadata resource_version %q is older than %q", raw, previous)
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO sync_resource_version(source_node,resource_id,resource_version) VALUES(?,?,?) ON CONFLICT(source_node,resource_id) DO UPDATE SET resource_version=excluded.resource_version`, sourceNode, resource, raw)
	return err
}

func applyNodeMetadata(ctx context.Context, tx *sql.Tx, id string, fields map[string]json.RawMessage) error {
	kind, _, err := ids.Parse(id)
	if err != nil || kind != ids.KindNode {
		return errors.New("node metadata resource must be a node identifier")
	}
	if raw, ok := fields["node"]; ok {
		var value string
		if err := json.Unmarshal(raw, &value); err != nil || value != id {
			return errors.New("node metadata envelope node must match resource")
		}
	}
	updates := make([]string, 0, 5)
	args := make([]any, 0, 6)
	for _, field := range []string{"label", "profile", "lifecycle"} {
		raw, ok := fields[field]
		if !ok {
			continue
		}
		var value string
		if err := json.Unmarshal(raw, &value); err != nil || strings.TrimSpace(value) == "" {
			return fmt.Errorf("node metadata field %s must be a non-empty string", field)
		}
		switch field {
		case "profile":
			if value != "agent" && value != "storage" && value != "relay" && value != "minimal" {
				return fmt.Errorf("node metadata profile %q is invalid", value)
			}
		case "lifecycle":
			if value != "long_term" && value != "resident" && value != "ephemeral" {
				return fmt.Errorf("node metadata lifecycle %q is invalid", value)
			}
		}
		updates = append(updates, field+"=?")
		args = append(args, value)
	}
	if len(updates) == 0 {
		// trust/state are receiver-owned authorization fields. A source may
		// legitimately include such a patch in its signed event stream; consume
		// it as a verified no-op so the source sequence and ACK do not stall.
		if protectedNodeFieldsOnly(fields, id) {
			return nil
		}
		return errors.New("node metadata event has no mutable fields")
	}
	args = append(args, id)
	result, err := tx.ExecContext(ctx, "UPDATE res_node SET "+strings.Join(updates, ",")+" WHERE id=? AND is_self=0", args...)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return fmt.Errorf("node metadata target %q is not a known remote node", id)
	}
	return nil
}

func protectedNodeFieldsOnly(fields map[string]json.RawMessage, id string) bool {
	if len(fields) == 0 {
		return false
	}
	for field, raw := range fields {
		switch field {
		case "trust", "state":
			// These fields are receiver-owned. Their signed presence is enough
			// to consume a source trust/state patch without applying it locally.
		case "node":
			var value string
			if json.Unmarshal(raw, &value) != nil || value != id {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func applyWorkspaceMetadata(ctx context.Context, tx *sql.Tx, item event.Event, fields map[string]json.RawMessage) error {
	parsedKind, _, err := ids.Parse(item.Resource)
	if err != nil || parsedKind != ids.KindWorkspace {
		return errors.New("workspace metadata resource must be a workspace identifier")
	}
	var label, kind, pathName, authority, state string
	if err := requiredString(fields, "label", &label); err != nil {
		return err
	}
	if err := requiredString(fields, "kind", &kind); err != nil {
		return err
	}
	if err := requiredString(fields, "path_name", &pathName); err != nil || !metadataPathName.MatchString(pathName) {
		return errors.New("workspace metadata path_name is invalid")
	}
	if err := requiredString(fields, "authority_node", &authority); err != nil {
		return err
	}
	if err := requiredString(fields, "state", &state); err != nil {
		return err
	}
	if kind != "plain" && kind != "git" && kind != "hybrid" {
		return fmt.Errorf("workspace metadata kind %q is invalid", kind)
	}
	if state != "active" && state != "archived" {
		return fmt.Errorf("workspace metadata state %q is invalid", state)
	}
	if authority != item.Node {
		return errors.New("workspace metadata authority differs from event source")
	}
	// A remote metadata event may refresh a workspace owned by its authority,
	// but it cannot take over a workspace already owned by another node.
	var existingAuthority string
	existingErr := tx.QueryRowContext(ctx, `SELECT authority_node FROM res_workspace WHERE id=?`, item.Resource).Scan(&existingAuthority)
	if existingErr != nil && !errors.Is(existingErr, sql.ErrNoRows) {
		return existingErr
	}
	if existingErr == nil && existingAuthority != "" && existingAuthority != item.Node {
		return errors.New("workspace metadata authority takeover denied")
	}
	var logicalPath string
	if raw, ok := fields["logical_path"]; ok && json.Unmarshal(raw, &logicalPath) != nil {
		return errors.New("workspace metadata logical_path is invalid")
	}
	if logicalPath == "" {
		logicalPath = "unimi://" + pathName + "/"
	}
	external := false
	if raw, ok := fields["external_changes"]; ok {
		if err := json.Unmarshal(raw, &external); err != nil {
			return errors.New("workspace metadata external_changes is invalid")
		}
	}
	var liveRevision *string
	if raw, ok := fields["live_revision"]; ok && string(raw) != "null" {
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return errors.New("workspace metadata live_revision is invalid")
		}
		liveRevision = &value
	}
	createdAt := item.At.UnixMilli()
	if createdAt <= 0 {
		return errors.New("workspace metadata event timestamp is invalid")
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO res_workspace(
			id,label,path_name,kind,authority_node,source_kind,source_path,state,
			authority_state,live_revision,external_changes,created_at,version,synced_at
		) VALUES(?,?,?,?,?,'remote',?,?, 'online',?,?,?,1,?)
		ON CONFLICT(id) DO UPDATE SET
			label=excluded.label,
			path_name=excluded.path_name,
			kind=excluded.kind,
			authority_node=excluded.authority_node,
			source_kind=excluded.source_kind,
			source_path=excluded.source_path,
			state=excluded.state,
			authority_state=excluded.authority_state,
			live_revision=excluded.live_revision,
			external_changes=excluded.external_changes,
			version=res_workspace.version+1,
			synced_at=excluded.synced_at`,
		string(item.Resource), label, pathName, kind, authority, logicalPath, state,
		liveRevision, external, createdAt, createdAt,
	)
	return err
}

func requiredString(fields map[string]json.RawMessage, name string, target *string) error {
	raw, ok := fields[name]
	if !ok || json.Unmarshal(raw, target) != nil || strings.TrimSpace(*target) == "" {
		return fmt.Errorf("metadata field %s must be a non-empty string", name)
	}
	return nil
}
