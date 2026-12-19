package resource

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/core/obs"
)

// NodeInput 指定本机信任登记中的节点。
type NodeInput struct {
	Node string `json:"node" pattern:"^node_[a-z0-9_]+$"`
}

// BindNodeRevoker 在服务启动时绑定活动连接的即时关闭动作。
func (m *Manager) BindNodeRevoker(closeNode func(string)) { m.closeNode = closeNode }

// RevokeNode 原子撤销信任与委托，保留公钥、资源及历史事实。
func (m *Manager) RevokeNode(ctx context.Context, node string) error {
	if node == m.node {
		return errs.New(errs.Precondition, "cannot_revoke_self", "不能撤销本机节点")
	}
	err := m.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var status string
		err := tx.QueryRowContext(ctx, `SELECT state FROM res_node WHERE id=? AND is_self=0`, node).Scan(&status)
		if errors.Is(err, sql.ErrNoRows) {
			return errs.New(errs.NotFound, "node_not_found", "节点不存在")
		}
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM authz_workspace_delegation WHERE delegate_node=?`, node); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM authz_node_delegation WHERE delegate_node=?`, node); err != nil {
			return err
		}
		if status == "revoked" {
			return nil
		}
		if _, err = tx.ExecContext(ctx, `UPDATE res_node SET state='revoked',can_act_for='[]' WHERE id=?`, node); err != nil {
			return err
		}
		data, _ := json.Marshal(map[string]string{"node": node, "state": "revoked"})
		return m.state.Emit(ctx, event.Event{Type: "node.state.changed", Resource: node, Op: obs.Context(ctx).Op, Data: data})
	})
	if err == nil && m.closeNode != nil {
		m.closeNode(node)
	}
	return err
}
