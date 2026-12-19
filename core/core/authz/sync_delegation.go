package authz

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/core/store"
)

var syncOperations = []string{"sync.summary", "sync.pull", "sync.resync"}

type SyncDelegationSetInput struct {
	DelegateNode string   `json:"delegate_node"`
	Operations   []string `json:"operations" doc:"允许的同步操作；至少一个"`
	Resources    []string `json:"resources"`
	ExpiresAt    int64    `json:"expires_at" doc:"Unix毫秒过期时间"`
}

type SyncDelegationResetInput struct {
	DelegateNode string `json:"delegate_node"`
}

type SyncDelegationListInput struct {
	DelegateNode string `json:"delegate_node,omitempty"`
}

type SyncDelegationRule struct {
	DelegateNode string `json:"delegate_node"`
	Operation    string `json:"operation"`
	Resource     string `json:"resource"`
	ExpiresAt    int64  `json:"expires_at"`
	UpdatedAt    int64  `json:"updated_at"`
	UpdatedBy    string `json:"updated_by"`
}

func validSyncOperation(operation string) bool { return slices.Contains(syncOperations, operation) }

func normalizeSyncScope(in SyncDelegationSetInput) (operations, resources []string, err error) {
	if in.DelegateNode == "" || len(in.Operations) == 0 || len(in.Resources) == 0 || in.ExpiresAt <= time.Now().UTC().UnixMilli() {
		return nil, nil, errs.New(errs.InvalidInput, "sync_delegation_scope_required", "同步委托需要节点、操作、资源和未来过期时间")
	}
	for _, operation := range in.Operations {
		if !validSyncOperation(operation) {
			return nil, nil, errs.New(errs.InvalidInput, "sync_delegation_operation_invalid", "同步委托操作只能使用sync.summary、sync.pull或sync.resync")
		}
		if !slices.Contains(operations, operation) {
			operations = append(operations, operation)
		}
	}
	for _, resource := range in.Resources {
		if resource == "" {
			return nil, nil, errs.New(errs.InvalidInput, "sync_delegation_resource_invalid", "同步委托资源不能为空")
		}
		if !slices.Contains(resources, resource) {
			resources = append(resources, resource)
		}
	}
	slices.Sort(operations)
	slices.Sort(resources)
	return operations, resources, nil
}

func (d *Delegations) syncResourceAuthority(ctx context.Context, tx *sql.Tx, resource string) error {
	if strings.HasPrefix(resource, "node_") {
		if resource != d.node {
			return denyDelegation("sync_resource_authority_required", "节点同步资源必须属于来源节点")
		}
		return nil
	}
	if strings.HasPrefix(resource, "ws_") {
		var authority, state string
		err := tx.QueryRowContext(ctx, `SELECT authority_node,state FROM res_workspace WHERE id=?`, resource).Scan(&authority, &state)
		if errors.Is(err, sql.ErrNoRows) || err == nil && (authority != d.node || state != "active") {
			return denyDelegation("sync_resource_authority_required", "工作区同步资源必须属于来源节点且处于active状态")
		}
		return err
	}
	return errs.New(errs.Precondition, "sync_resource_unavailable", "当前节点未适配该同步资源").With("resource", resource)
}

func (d *Delegations) syncSet(ctx context.Context, in SyncDelegationSetInput) ([]SyncDelegationRule, error) {
	if in.DelegateNode == d.node {
		return nil, errs.New(errs.InvalidInput, "sync_delegation_node_invalid", "同步委托目标必须是其他节点")
	}
	operations, resources, err := normalizeSyncScope(in)
	if err != nil {
		return nil, err
	}
	updatedAt := time.Now().UTC().UnixMilli()
	updatedBy := Identity(ctx).ID
	result := make([]SyncDelegationRule, 0, len(operations)*len(resources))
	err = d.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := d.localOwner(ctx, tx); err != nil {
			return err
		}
		var state string
		if err := tx.QueryRowContext(ctx, `SELECT state FROM res_node WHERE id=?`, in.DelegateNode).Scan(&state); errors.Is(err, sql.ErrNoRows) || err == nil && state != "trusted" {
			return denyDelegation("delegate_node_untrusted", "被委托节点未知或已撤销")
		} else if err != nil {
			return err
		}
		for _, resource := range resources {
			if err := d.syncResourceAuthority(ctx, tx, resource); err != nil {
				return err
			}
		}
		for _, operation := range operations {
			for _, resource := range resources {
				if _, err := tx.ExecContext(ctx, `INSERT INTO authz_sync_delegation(delegate_node,operation,resource,expires_at,updated_at,updated_by) VALUES(?,?,?,?,?,?) ON CONFLICT(delegate_node,operation,resource) DO UPDATE SET expires_at=excluded.expires_at,updated_at=excluded.updated_at,updated_by=excluded.updated_by`, in.DelegateNode, operation, resource, in.ExpiresAt, updatedAt, updatedBy); err != nil {
					return err
				}
				result = append(result, SyncDelegationRule{DelegateNode: in.DelegateNode, Operation: operation, Resource: resource, ExpiresAt: in.ExpiresAt, UpdatedAt: updatedAt, UpdatedBy: updatedBy})
			}
		}
		return nil
	})
	return result, err
}

func (d *Delegations) SyncSet(ctx context.Context, in SyncDelegationSetInput) ([]SyncDelegationRule, error) {
	return d.syncSet(ctx, in)
}

func (d *Delegations) syncReset(ctx context.Context, in SyncDelegationResetInput) error {
	if in.DelegateNode == "" {
		return errs.New(errs.InvalidInput, "sync_delegation_node_required", "同步委托需要目标节点")
	}
	return d.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := d.localOwner(ctx, tx); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM authz_sync_delegation WHERE delegate_node=?`, in.DelegateNode)
		return err
	})
}

func (d *Delegations) SyncReset(ctx context.Context, in SyncDelegationResetInput) error {
	return d.syncReset(ctx, in)
}

func (d *Delegations) syncList(ctx context.Context, in SyncDelegationListInput) ([]SyncDelegationRule, error) {
	result := []SyncDelegationRule{}
	err := d.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := d.localOwner(ctx, tx); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT delegate_node,operation,resource,expires_at,updated_at,updated_by FROM authz_sync_delegation WHERE (?='' OR delegate_node=?) ORDER BY delegate_node,operation,resource`, in.DelegateNode, in.DelegateNode)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var rule SyncDelegationRule
			if err := rows.Scan(&rule.DelegateNode, &rule.Operation, &rule.Resource, &rule.ExpiresAt, &rule.UpdatedAt, &rule.UpdatedBy); err != nil {
				return err
			}
			result = append(result, rule)
		}
		return rows.Err()
	})
	return result, err
}

func (d *Delegations) SyncList(ctx context.Context, in SyncDelegationListInput) ([]SyncDelegationRule, error) {
	return d.syncList(ctx, in)
}

func (d *Delegations) checkSync(ctx context.Context, request Request) error {
	p := Identity(ctx)
	if p.ViaNode == "" {
		return (LocalPolicy{}).Check(ctx, request)
	}
	if p.ViaNode == d.node || request.Node != d.node || len(request.Resources) == 0 || !validSyncOperation(request.Operation) {
		return denyDelegation("sync_delegation_scope_required", "同步委托需要来源节点和明确资源范围")
	}
	return d.CheckSyncPeer(ctx, p.ViaNode, request.Operation, request.Resources)
}

// CheckSyncPeer checks the independent node-bound sync capability for a
// transport event/ack callback. It intentionally does not consult ordinary
// principal delegation or can_act_for.
func (d *Delegations) CheckSyncPeer(ctx context.Context, peer, operation string, resources []string) error {
	return d.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		return d.CheckSyncPeerTx(ctx, tx, peer, operation, resources)
	})
}

// CheckSyncPeerTx is the transaction form used while applying an event. The
// scope decision and the metadata projection then commit atomically.
func (d *Delegations) CheckSyncPeerTx(ctx context.Context, tx *sql.Tx, peer, operation string, resources []string) error {
	if tx == nil || peer == "" || !validSyncOperation(operation) || len(resources) == 0 {
		return denyDelegation("sync_delegation_scope_required", "同步委托需要来源节点和明确资源范围")
	}
	now := time.Now().UTC().UnixMilli()
	var state string
	if err := tx.QueryRowContext(ctx, `SELECT state FROM res_node WHERE id=?`, peer).Scan(&state); errors.Is(err, sql.ErrNoRows) || err == nil && state != "trusted" {
		return denyDelegation("delegate_node_untrusted", "来源节点未知或已撤销")
	} else if err != nil {
		return err
	}
	for _, resource := range resources {
		if resource == "" {
			return denyDelegation("sync_delegation_scope_required", "同步委托资源不能为空")
		}
		var expires int64
		err := tx.QueryRowContext(ctx, `SELECT expires_at FROM authz_sync_delegation WHERE delegate_node=? AND operation=? AND resource=?`, peer, operation, resource).Scan(&expires)
		if errors.Is(err, sql.ErrNoRows) || err == nil && expires <= now {
			return denyDelegation("sync_delegation_expired", "同步委托不存在或已经过期")
		} else if err != nil {
			return err
		}
	}
	return nil
}

// SyncDelegation exposes the explicit management methods for callers that do
// not need the broader principal delegation surface.
type SyncDelegation struct{ delegations *Delegations }

func NewSyncDelegation(state *store.Store, node string) *SyncDelegation {
	return &SyncDelegation{delegations: NewDelegations(state, node)}
}

func (s *SyncDelegation) Set(ctx context.Context, in SyncDelegationSetInput) ([]SyncDelegationRule, error) {
	return s.delegations.syncSet(ctx, in)
}
func (s *SyncDelegation) Reset(ctx context.Context, in SyncDelegationResetInput) error {
	return s.delegations.syncReset(ctx, in)
}
func (s *SyncDelegation) List(ctx context.Context, in SyncDelegationListInput) ([]SyncDelegationRule, error) {
	return s.delegations.syncList(ctx, in)
}
