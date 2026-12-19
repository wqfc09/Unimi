package resource

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/core/obs"
)

// NodeUpdateInput 更新已登记节点的显示元数据与生命周期档位。
// 节点路径名和公钥属于不可变身份，不在输入中提供更新入口。
type NodeUpdateInput struct {
	Node      string  `json:"node" pattern:"^node_[a-z0-9_]+$"`
	Label     *string `json:"label,omitempty"`
	Lifecycle *string `json:"lifecycle,omitempty" enum:"long_term,resident,ephemeral"`
	Trust     *string `json:"trust,omitempty" enum:"own,family,commercial"`
}

// UpdateNode 在一个事务内更新节点并写出 node.state.changed 事件。
func (m *Manager) UpdateNode(ctx context.Context, input NodeUpdateInput) (Node, error) {
	if kind, _, err := ids.Parse(input.Node); err != nil || kind != ids.KindNode {
		return Node{}, errs.New(errs.InvalidInput, "invalid_node_id", "节点需要合法的 node_ 标识")
	}
	if input.Label == nil && input.Lifecycle == nil && input.Trust == nil {
		return Node{}, errs.New(errs.InvalidInput, "empty_node_patch", "节点更新至少需要一个字段")
	}
	if input.Label != nil && strings.TrimSpace(*input.Label) == "" {
		return Node{}, errs.New(errs.InvalidInput, "label_required", "节点需要名称")
	}
	if input.Lifecycle != nil && !validLifecycle(*input.Lifecycle) {
		return Node{}, errs.New(errs.InvalidInput, "invalid_node_lifecycle", "节点生命周期档位无效")
	}
	if input.Trust != nil && !validTrust(*input.Trust) {
		return Node{}, errs.New(errs.InvalidInput, "invalid_node_trust", "节点信任档位无效")
	}

	var updated Node
	err := m.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var canActFor string
		var current Node
		err := tx.QueryRowContext(ctx, `SELECT id,label,path_name,pubkey,profile,platform,can_act_for,is_self,state,lifecycle,trust FROM res_node WHERE id=?`, input.Node).
			Scan(&current.ID, &current.Label, &current.PathName, &current.PublicKey, &current.Profile, &current.Platform, &canActFor, &current.IsSelf, &current.State, &current.Lifecycle, &current.Trust)
		if errors.Is(err, sql.ErrNoRows) {
			return errs.New(errs.NotFound, "node_not_found", "节点不存在")
		}
		if err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(canActFor), &current.CanActFor); err != nil {
			return errs.Wrap(err, errs.Unavailable, "invalid_representatives", "节点代表关系无法解码")
		}

		changes := make([]string, 0, 3)
		args := make([]any, 0, 4)
		data := make(map[string]any, 3)
		if input.Label != nil && current.Label != *input.Label {
			changes = append(changes, "label=?")
			args = append(args, *input.Label)
			data["label"] = *input.Label
		}
		if input.Lifecycle != nil && current.Lifecycle != *input.Lifecycle {
			changes = append(changes, "lifecycle=?")
			args = append(args, *input.Lifecycle)
			data["lifecycle"] = *input.Lifecycle
		}
		if input.Trust != nil && current.Trust != *input.Trust {
			changes = append(changes, "trust=?")
			args = append(args, *input.Trust)
			data["trust"] = *input.Trust
		}

		if len(changes) != 0 {
			args = append(args, input.Node)
			query := `UPDATE res_node SET ` + strings.Join(changes, ",") + ` WHERE id=?`
			if _, err := tx.ExecContext(ctx, query, args...); err != nil {
				return err
			}
			encoded, err := json.Marshal(data)
			if err != nil {
				return err
			}
			if err := m.state.Emit(ctx, event.Event{Type: event.NodeStateChanged, Resource: input.Node, Op: obs.Context(ctx).Op, Data: encoded}); err != nil {
				return err
			}
			current.Label = valueOr(current.Label, input.Label)
			current.Lifecycle = valueOr(current.Lifecycle, input.Lifecycle)
			current.Trust = valueOr(current.Trust, input.Trust)
		}
		updated = current
		return nil
	})
	return updated, err
}

func valueOr(current string, update *string) string {
	if update == nil {
		return current
	}
	return *update
}

func validLifecycle(value string) bool {
	switch value {
	case "long_term", "resident", "ephemeral":
		return true
	default:
		return false
	}
}

func validTrust(value string) bool {
	switch value {
	case "own", "family", "commercial":
		return true
	default:
		return false
	}
}
