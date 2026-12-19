package sync

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/wqfc09/unimi/core/contract/base"
	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/store"
)

// PeerResource is a local bootstrap intent. It never grants the peer access;
// the source node's expiring authz_sync_delegation remains authoritative.
type PeerResource struct {
	Peer       string `json:"peer"`
	ResourceID string `json:"resource_id"`
	Enabled    bool   `json:"enabled"`
}

type PeerResourceListInput struct {
	Peer string `json:"peer,omitempty"`
}

type PeerResourceSetInput struct {
	Peer       string `json:"peer"`
	ResourceID string `json:"resource_id"`
	Enabled    bool   `json:"enabled"`
}

type PeerResourceDeleteInput struct {
	Peer       string `json:"peer"`
	ResourceID string `json:"resource_id"`
}

type PeerModeSetInput struct {
	Peer string `json:"peer"`
	Mode string `json:"mode" enum:"idle,linked"`
}

// PeerManifest exposes the owner-only management surface for the local
// sync_peer_resource bootstrap intent. The scheduler consumes the table
// directly; transport does not expose resource discovery.
type PeerManifest struct {
	state *store.Store
	node  string
	wake  func()
}

func NewPeerManifest(state *store.Store, node string) (*PeerManifest, error) {
	if state == nil || node == "" {
		return nil, errs.New(errs.InvalidInput, "sync_manifest_config_invalid", "同步引导清单需要状态库和节点身份")
	}
	return &PeerManifest{state: state, node: node}, nil
}

// BindWake lets the app wake the scheduler after a local manifest change.
// The callback is process-local and does not grant or transmit authority.
func (m *PeerManifest) BindWake(wake func()) { m.wake = wake }

func (m *PeerManifest) wakeSync() {
	if m.wake != nil {
		m.wake()
	}
}

func (m *PeerManifest) localOwner(ctx context.Context, tx *sql.Tx) error {
	p := authz.Identity(ctx)
	if p.ID == "" || p.ViaNode != "" || !p.Access.Owner || p.Access.ReadOnly {
		return errs.New(errs.PermissionDenied, "local_owner_required", "同步引导清单管理需要本机已验证主人身份")
	}
	var owner bool
	err := tx.QueryRowContext(ctx, `SELECT is_owner FROM authz_principal WHERE id=?`, p.ID).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !owner {
		return errs.New(errs.PermissionDenied, "local_owner_required", "同步引导清单管理需要本机主人身份")
	}
	return err
}

func (m *PeerManifest) validate(peer, resource string) error {
	if peer == "" || peer == m.node || resource == "" {
		return errs.New(errs.InvalidInput, "sync_peer_resource_invalid", "同步引导资源需要不同于本机的节点和资源")
	}
	if !strings.HasPrefix(resource, "node_") && !strings.HasPrefix(resource, "ws_") {
		return errs.New(errs.Precondition, "sync_resource_unavailable", "当前节点未适配该同步资源").With("resource", resource)
	}
	return nil
}

func (m *PeerManifest) checkPeer(ctx context.Context, tx *sql.Tx, peer string) error {
	var state string
	if err := tx.QueryRowContext(ctx, `SELECT state FROM res_node WHERE id=? AND is_self=0`, peer).Scan(&state); errors.Is(err, sql.ErrNoRows) {
		return errs.New(errs.NotFound, "sync_peer_not_configured", "同步节点尚未配置").With("peer", peer)
	} else if err != nil {
		return err
	} else if state != "trusted" {
		return errs.New(errs.PermissionDenied, "sync_peer_untrusted", "同步节点未知或已撤销").With("peer", peer)
	}
	var configured int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM sync_peer WHERE peer=?`, peer).Scan(&configured); errors.Is(err, sql.ErrNoRows) {
		return errs.New(errs.NotFound, "sync_peer_not_configured", "同步节点尚未配置").With("peer", peer)
	} else if err != nil {
		return err
	}
	return nil
}

// Set creates or updates a bootstrap entry. Enabled=false is the explicit
// disable operation; deleting the row is available through Delete.
func (m *PeerManifest) Set(ctx context.Context, in PeerResourceSetInput) (PeerResource, error) {
	if err := m.validate(in.Peer, in.ResourceID); err != nil {
		return PeerResource{}, err
	}
	var result PeerResource
	err := m.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := m.localOwner(ctx, tx); err != nil {
			return err
		}
		if err := m.checkPeer(ctx, tx, in.Peer); err != nil {
			return err
		}
		enabled := 0
		if in.Enabled {
			enabled = 1
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO sync_peer_resource(peer,resource_id,enabled) VALUES(?,?,?) ON CONFLICT(peer,resource_id) DO UPDATE SET enabled=excluded.enabled`, in.Peer, in.ResourceID, enabled); err != nil {
			return err
		}
		result = PeerResource(in)
		return nil
	})
	if err == nil {
		m.wakeSync()
	}
	return result, err
}

func (m *PeerManifest) Delete(ctx context.Context, in PeerResourceDeleteInput) error {
	if err := m.validate(in.Peer, in.ResourceID); err != nil {
		return err
	}
	err := m.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := m.localOwner(ctx, tx); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `DELETE FROM sync_peer_resource WHERE peer=? AND resource_id=?`, in.Peer, in.ResourceID)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if count != 1 {
			return errs.New(errs.NotFound, "sync_peer_resource_not_configured", "同步引导资源尚未配置")
		}
		return nil
	})
	if err == nil {
		m.wakeSync()
	}
	return err
}

func (m *PeerManifest) List(ctx context.Context, in PeerResourceListInput) ([]PeerResource, error) {
	result := []PeerResource{}
	err := m.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := m.localOwner(ctx, tx); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT peer,resource_id,enabled FROM sync_peer_resource WHERE (?='' OR peer=?) ORDER BY peer,resource_id`, in.Peer, in.Peer)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var item PeerResource
			var enabled int
			if err := rows.Scan(&item.Peer, &item.ResourceID, &enabled); err != nil {
				return err
			}
			item.Enabled = enabled == 1
			result = append(result, item)
		}
		return rows.Err()
	})
	return result, err
}

// SetMode is the explicit collaboration cadence switch. Sync-only channel
// establishment never changes this durable mode.
func (m *PeerManifest) SetMode(ctx context.Context, in PeerModeSetInput) error {
	if in.Mode != "idle" && in.Mode != "linked" {
		return errs.New(errs.InvalidInput, "sync_peer_mode_invalid", "同步节点模式只能是idle或linked")
	}
	err := m.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := m.localOwner(ctx, tx); err != nil {
			return err
		}
		if err := m.checkPeer(ctx, tx, in.Peer); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE sync_peer SET mode=?,stale=0 WHERE peer=?`, in.Mode, in.Peer)
		return err
	})
	if err == nil {
		m.wakeSync()
	}
	return err
}

// Definitions registers the owner-only local management operations. sync.*
// transport definitions remain on Replica and are intentionally internal.
func (m *PeerManifest) Definitions() []op.Def {
	return []op.Def{
		{Name: "sync.peer_resource.list", Summary: "列出本机同步引导资源意图", Risk: op.RiskRead, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Input: PeerResourceListInput{}, Output: []PeerResource{}, Handler: func(ctx context.Context, args any, _ base.WorkHandle) (any, error) {
			return m.List(ctx, args.(PeerResourceListInput))
		}},
		{Name: "sync.peer_resource.set", Summary: "创建或启停本机同步引导资源意图", Risk: op.RiskAdmin, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Input: PeerResourceSetInput{}, Output: PeerResource{}, Handler: func(ctx context.Context, args any, _ base.WorkHandle) (any, error) {
			return m.Set(ctx, args.(PeerResourceSetInput))
		}},
		{Name: "sync.peer_resource.delete", Summary: "删除本机同步引导资源意图", Risk: op.RiskAdmin, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Input: PeerResourceDeleteInput{}, Handler: func(ctx context.Context, args any, _ base.WorkHandle) (any, error) {
			return nil, m.Delete(ctx, args.(PeerResourceDeleteInput))
		}},
		{Name: "sync.peer.mode.set", Summary: "显式设置节点协作同步频率", Risk: op.RiskAdmin, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Input: PeerModeSetInput{}, Handler: func(ctx context.Context, args any, _ base.WorkHandle) (any, error) {
			return nil, m.SetMode(ctx, args.(PeerModeSetInput))
		}},
	}
}
