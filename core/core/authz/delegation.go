package authz

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/store"
)

// Delegations 保存本机授予其他节点的代表权限，并检查项目上的有效授权。
type Delegations struct {
	state *store.Store
	node  string
}

func NewDelegations(state *store.Store, node string) *Delegations {
	return &Delegations{state: state, node: node}
}

// DelegationTargetInput 的空 Workspace 指向机器默认规则。
type DelegationTargetInput struct {
	DelegateNode string `json:"delegate_node"`
	Principal    string `json:"principal"`
	Workspace    string `json:"workspace,omitempty"`
}

// DelegationSetInput 必须显式给出 Allow；空数组保存为拒绝全部。
type DelegationSetInput struct {
	DelegateNode string   `json:"delegate_node"`
	Principal    string   `json:"principal"`
	Workspace    string   `json:"workspace,omitempty"`
	Allow        []string `json:"allow"`
}

type DelegationListInput struct {
	DelegateNode string `json:"delegate_node,omitempty"`
	Principal    string `json:"principal,omitempty"`
}

// DelegationRule 只列显式规则；project 完整覆盖 default。
type DelegationRule struct {
	Scope        string    `json:"scope"`
	DelegateNode string    `json:"delegate_node"`
	Principal    string    `json:"principal"`
	Workspace    string    `json:"workspace,omitempty"`
	Allow        []op.Risk `json:"allow"`
	UpdatedAt    int64     `json:"updated_at"`
	UpdatedBy    string    `json:"updated_by"`
}

func denyDelegation(reason, message string) error {
	return errs.New(errs.PermissionDenied, reason, message)
}

func delegationActions(allow []string) ([]op.Risk, error) {
	if allow == nil {
		return nil, errs.New(errs.InvalidInput, "delegation_allow_required", "必须显式给出 allow 数组")
	}
	for _, risk := range allow {
		switch risk {
		case "read", "write", "exec":
		default:
			return nil, errs.New(errs.InvalidInput, "invalid_delegation_action", "委托动作仅支持 read、write、exec")
		}
	}
	result := []op.Risk{}
	for _, risk := range []op.Risk{op.RiskRead, op.RiskWrite, op.RiskExec} {
		if slices.Contains(allow, string(risk)) {
			result = append(result, risk)
		}
	}
	return result, nil
}

func decodeDelegationActions(raw string) ([]op.Risk, error) {
	var allow []string
	if err := json.Unmarshal([]byte(raw), &allow); err != nil {
		return nil, errs.Wrap(err, errs.Unavailable, "invalid_delegation_record", "持久授权动作无法解码")
	}
	actions, err := delegationActions(allow)
	if err != nil {
		return nil, errs.Wrap(err, errs.Unavailable, "invalid_delegation_record", "持久授权包含无效动作")
	}
	return actions, nil
}

func (d *Delegations) localOwner(ctx context.Context, tx *sql.Tx) error {
	p := Identity(ctx)
	if p.ID == "" || p.ViaNode != "" || !p.Access.Owner || p.Access.ReadOnly {
		return denyDelegation("local_owner_required", "委托管理需要本机已验证主人身份")
	}
	var owner bool
	err := tx.QueryRowContext(ctx, `SELECT is_owner FROM authz_principal WHERE id=?`, p.ID).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !owner {
		return denyDelegation("local_owner_required", "本机主体没有主人权限")
	}
	return err
}

func (d *Delegations) target(ctx context.Context, tx *sql.Tx, in DelegationTargetInput) error {
	var state string
	err := tx.QueryRowContext(ctx, `SELECT state FROM res_node WHERE id=?`, in.DelegateNode).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) || err == nil && state != "trusted" {
		return denyDelegation("delegate_node_untrusted", "被委托节点未知或已撤销")
	}
	if err != nil {
		return err
	}
	var principal string
	err = tx.QueryRowContext(ctx, `SELECT id FROM authz_principal WHERE id=?`, in.Principal).Scan(&principal)
	if errors.Is(err, sql.ErrNoRows) {
		return denyDelegation("principal_unknown", "本机尚未登记该主体")
	}
	if err != nil {
		return err
	}
	if in.Workspace != "" {
		return d.workspace(ctx, tx, in.Workspace)
	}
	return nil
}

func (d *Delegations) workspace(ctx context.Context, tx *sql.Tx, id string) error {
	var present int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM res_workspace WHERE id=? AND id LIKE 'ws\_%' ESCAPE '\' AND authority_node=? AND state='active'`, id, d.node).Scan(&present)
	if errors.Is(err, sql.ErrNoRows) {
		return denyDelegation("delegation_workspace_required", "委托仅适用于本机已登记且活跃的工作区")
	}
	return err
}

func (d *Delegations) Set(ctx context.Context, in DelegationSetInput) (DelegationRule, error) {
	allow, err := delegationActions(in.Allow)
	if err != nil {
		return DelegationRule{}, err
	}
	rule := DelegationRule{Scope: "default", DelegateNode: in.DelegateNode, Principal: in.Principal, Workspace: in.Workspace, Allow: allow, UpdatedAt: time.Now().UTC().UnixMilli(), UpdatedBy: Identity(ctx).ID}
	if in.Workspace != "" {
		rule.Scope = "project"
	}
	encoded, err := json.Marshal(allow)
	if err != nil {
		return DelegationRule{}, err
	}
	err = d.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := d.localOwner(ctx, tx); err != nil {
			return err
		}
		if err := d.target(ctx, tx, DelegationTargetInput{in.DelegateNode, in.Principal, in.Workspace}); err != nil {
			return err
		}
		var err error
		if in.Workspace == "" {
			_, err = tx.ExecContext(ctx, `INSERT INTO authz_node_delegation(delegate_node,principal,allow,updated_at,updated_by) VALUES(?,?,?,?,?) ON CONFLICT(delegate_node,principal) DO UPDATE SET allow=excluded.allow,updated_at=excluded.updated_at,updated_by=excluded.updated_by`, in.DelegateNode, in.Principal, string(encoded), rule.UpdatedAt, rule.UpdatedBy)
		} else {
			_, err = tx.ExecContext(ctx, `INSERT INTO authz_workspace_delegation(delegate_node,principal,workspace,allow,updated_at,updated_by) VALUES(?,?,?,?,?,?) ON CONFLICT(delegate_node,principal,workspace) DO UPDATE SET allow=excluded.allow,updated_at=excluded.updated_at,updated_by=excluded.updated_by`, in.DelegateNode, in.Principal, in.Workspace, string(encoded), rule.UpdatedAt, rule.UpdatedBy)
		}
		if err != nil {
			return err
		}
		return d.syncRepresentatives(ctx, tx, in.DelegateNode)
	})
	return rule, err
}

// Reset 删除指定规则；删除默认规则时保留所有项目覆盖。
func (d *Delegations) Reset(ctx context.Context, in DelegationTargetInput) error {
	return d.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := d.localOwner(ctx, tx); err != nil {
			return err
		}
		var err error
		if in.Workspace == "" {
			_, err = tx.ExecContext(ctx, `DELETE FROM authz_node_delegation WHERE delegate_node=? AND principal=?`, in.DelegateNode, in.Principal)
		} else {
			_, err = tx.ExecContext(ctx, `DELETE FROM authz_workspace_delegation WHERE delegate_node=? AND principal=? AND workspace=?`, in.DelegateNode, in.Principal, in.Workspace)
		}
		if err != nil {
			return err
		}
		return d.syncRepresentatives(ctx, tx, in.DelegateNode)
	})
}

func (d *Delegations) syncRepresentatives(ctx context.Context, tx *sql.Tx, node string) error {
	rows, err := tx.QueryContext(ctx, `SELECT principal FROM authz_node_delegation WHERE delegate_node=? AND allow<>'[]' UNION SELECT principal FROM authz_workspace_delegation WHERE delegate_node=? AND allow<>'[]' ORDER BY principal`, node, node)
	if err != nil {
		return err
	}
	defer rows.Close()
	principals := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		principals = append(principals, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	encoded, err := json.Marshal(principals)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE res_node SET can_act_for=? WHERE id=?`, string(encoded), node)
	return err
}

func (d *Delegations) List(ctx context.Context, in DelegationListInput) ([]DelegationRule, error) {
	result := []DelegationRule{}
	err := d.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := d.localOwner(ctx, tx); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT scope,delegate_node,principal,workspace,allow,updated_at,updated_by FROM (SELECT 'default' AS scope,delegate_node,principal,'' AS workspace,allow,updated_at,updated_by FROM authz_node_delegation UNION ALL SELECT 'project',delegate_node,principal,workspace,allow,updated_at,updated_by FROM authz_workspace_delegation) WHERE (?='' OR delegate_node=?) AND (?='' OR principal=?) ORDER BY delegate_node,principal,scope,workspace`, in.DelegateNode, in.DelegateNode, in.Principal, in.Principal)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var rule DelegationRule
			var raw string
			if err := rows.Scan(&rule.Scope, &rule.DelegateNode, &rule.Principal, &rule.Workspace, &raw, &rule.UpdatedAt, &rule.UpdatedBy); err != nil {
				return err
			}
			rule.Allow, err = decodeDelegationActions(raw)
			if err != nil {
				return err
			}
			result = append(result, rule)
		}
		return rows.Err()
	})
	return result, err
}

// Check 在委托请求上同时限制节点信任、主体本机权限及每个工作区的有效规则。
func (d *Delegations) Check(ctx context.Context, request Request) error {
	if validSyncOperation(request.Operation) {
		return d.checkSync(ctx, request)
	}
	p := Identity(ctx)
	if p.ViaNode == "" {
		return (LocalPolicy{}).Check(ctx, request)
	}
	if p.ID == "" || request.Node != d.node || len(request.Resources) == 0 {
		return denyDelegation("delegation_scope_required", "委托请求需要本机目标和明确工作区")
	}
	switch request.Risk {
	case op.RiskRead, op.RiskWrite, op.RiskExec:
	default:
		return denyDelegation("delegation_action_denied", "该风险等级不在可委托动作中")
	}
	return d.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var state, rawRepresentatives string
		err := tx.QueryRowContext(ctx, `SELECT state,can_act_for FROM res_node WHERE id=?`, p.ViaNode).Scan(&state, &rawRepresentatives)
		if errors.Is(err, sql.ErrNoRows) || err == nil && state != "trusted" {
			return denyDelegation("delegate_node_untrusted", "来源节点未知或已撤销")
		}
		if err != nil {
			return err
		}
		var representatives []string
		if err := json.Unmarshal([]byte(rawRepresentatives), &representatives); err != nil {
			return errs.Wrap(err, errs.Unavailable, "invalid_representatives", "节点代表关系无法解码")
		}
		if !slices.Contains(representatives, p.ID) {
			return denyDelegation("principal_not_represented", "来源节点不能代表该主体")
		}
		var owner bool
		err = tx.QueryRowContext(ctx, `SELECT is_owner FROM authz_principal WHERE id=?`, p.ID).Scan(&owner)
		if errors.Is(err, sql.ErrNoRows) {
			return denyDelegation("principal_unknown", "本机尚未登记该主体")
		}
		if err != nil {
			return err
		}
		if request.Risk != op.RiskRead && (!owner || p.Access.ReadOnly) {
			return denyDelegation("read_only_profile", "该主体在本机仅有读取权限")
		}
		for _, workspace := range request.Resources {
			if err := d.workspace(ctx, tx, workspace); err != nil {
				return err
			}
			var raw string
			err := tx.QueryRowContext(ctx, `SELECT allow FROM (SELECT allow,0 AS priority FROM authz_workspace_delegation WHERE delegate_node=? AND principal=? AND workspace=? UNION ALL SELECT allow,1 FROM authz_node_delegation WHERE delegate_node=? AND principal=?) ORDER BY priority LIMIT 1`, p.ViaNode, p.ID, workspace, p.ViaNode, p.ID).Scan(&raw)
			if errors.Is(err, sql.ErrNoRows) {
				return denyDelegation("delegation_rule_missing", "工作区没有有效委托授权")
			}
			if err != nil {
				return err
			}
			allow, err := decodeDelegationActions(raw)
			if err != nil {
				return err
			}
			if !slices.Contains(allow, request.Risk) {
				return denyDelegation("delegation_action_denied", "工作区委托规则拒绝该动作")
			}
		}
		return nil
	})
}
