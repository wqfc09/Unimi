package resource

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
)

type reader struct {
	manager *Manager
	policy  authz.Authorizer
}

// NewReader 绑定登记数据库与授权器；缺失依赖时读取明确返回 unavailable。
func NewReader(manager *Manager, policy authz.Authorizer) host.ResourceReader {
	return &reader{manager: manager, policy: policy}
}

func (r *reader) Get(ctx context.Context, ref host.ResourceRef) (host.Resource, error) {
	if r.manager == nil || r.policy == nil {
		return host.Resource{}, errs.New(errs.Unavailable, "resources_not_integrated", "资源读取需要登记管理器与授权器")
	}
	kind, _, err := ids.Parse(ref.ID)
	if err != nil || string(kind) != ref.Kind {
		return host.Resource{}, errs.New(errs.InvalidInput, "invalid_resource_ref", "资源种类与完整标识不匹配")
	}
	if ref.Workspace != "" {
		parentKind, _, err := ids.Parse(ref.Workspace)
		if err != nil || parentKind != ids.KindWorkspace {
			return host.Resource{}, errs.New(errs.InvalidInput, "invalid_workspace_id", "资源父级需要完整工作区标识")
		}
	}
	workspace := ref.Workspace
	switch kind {
	case ids.KindWorkspace:
		if workspace != "" && workspace != ref.ID {
			return host.Resource{}, errs.New(errs.InvalidInput, "resource_parent_mismatch", "工作区与声明父级不一致")
		}
		workspace = ref.ID
	case ids.KindSnapshot:
		if workspace == "" {
			return host.Resource{}, errs.New(errs.InvalidInput, "snapshot_workspace_required", "快照必须提供工作区与编号")
		}
	case ids.KindCandidate:
		// 先取得真实归属；客户端的父级只用来检查一致性，不能授予范围。
		err = r.manager.state.DB().QueryRowContext(ctx, `SELECT workspace FROM res_candidate WHERE id=?`, ref.ID).Scan(&workspace)
		if err != nil {
			return host.Resource{}, readError(err)
		}
	case ids.KindNode:
	default:
		return host.Resource{}, errs.New(errs.InvalidInput, "unsupported_resource_kind", "只支持节点、工作区、快照与候选登记")
	}
	var authority string
	if workspace != "" {
		if err := r.manager.state.DB().QueryRowContext(ctx, `SELECT authority_node FROM res_workspace WHERE id=?`, workspace).Scan(&authority); err != nil {
			return host.Resource{}, readError(err)
		}
	} else if authz.Identity(ctx).ViaNode != "" {
		return host.Resource{}, errs.New(errs.PermissionDenied, "resource_scope_required", "远端资源读取需要明确工作区范围")
	}
	request := authz.Request{Node: r.manager.node, Operation: "resources.get", Risk: op.RiskRead}
	if workspace != "" {
		request.Resources = []string{workspace}
	}
	if err := r.policy.Check(ctx, request); err != nil {
		return host.Resource{}, err
	}
	if kind == ids.KindCandidate && ref.Workspace != "" && ref.Workspace != workspace || kind == ids.KindNode && workspace != "" && authority != ref.ID {
		return host.Resource{}, errs.New(errs.InvalidInput, "resource_parent_mismatch", "资源登记与声明父级不一致")
	}
	result := host.Resource{ID: ref.ID, Kind: ref.Kind, Node: authority}
	var data any
	switch kind {
	case ids.KindNode:
		var node host.NodeData
		result.Node = ref.ID
		err = r.manager.state.DB().QueryRowContext(ctx, `SELECT label,path_name,pubkey,profile,platform,is_self,state,lifecycle FROM res_node WHERE id=?`, ref.ID).Scan(&node.Label, &node.PathName, &node.PublicKey, &node.Profile, &node.Platform, &node.IsSelf, &node.State, &node.Lifecycle)
		data = node
	case ids.KindWorkspace:
		var w host.WorkspaceData
		var localDirs string
		err = r.manager.state.DB().QueryRowContext(ctx, `SELECT label,path_name,kind,source_kind,local_dirs,state,authority_state,latest_snapshot,live_revision,created_at,version FROM res_workspace WHERE id=?`, ref.ID).Scan(&w.Label, &w.PathName, &w.Kind, &w.SourceKind, &localDirs, &w.State, &w.AuthorityState, &w.LatestSnapshot, &w.LiveRevision, &w.CreatedAt, &result.Version)
		if err == nil {
			if unmarshalErr := json.Unmarshal([]byte(localDirs), &w.LocalDirs); unmarshalErr != nil {
				err = errs.Wrap(unmarshalErr, errs.Unavailable, "workspace_local_dirs_invalid", "工作区派生目录登记不可解析")
			}
		}
		data = w
	case ids.KindSnapshot:
		s := host.SnapshotData{Workspace: workspace}
		err = r.manager.state.DB().QueryRowContext(ctx, `SELECT base,reason,abandoned,created_at,source_revision FROM res_snapshot WHERE workspace=? AND id=?`, workspace, ref.ID).Scan(&s.Base, &s.Reason, &s.Abandoned, &s.CreatedAt, &s.SourceRevision)
		data = s
	case ids.KindCandidate:
		c := host.CandidateData{Workspace: workspace}
		err = r.manager.state.DB().QueryRowContext(ctx, `SELECT base_snapshot,base_resource_version,checkout_id,origin_kind,payload_kind,state,result_snapshot,created_at,version FROM res_candidate WHERE id=? AND workspace=?`, ref.ID, workspace).Scan(&c.BaseSnapshot, &c.BaseResourceVersion, &c.CheckoutID, &c.OriginKind, &c.PayloadKind, &c.State, &c.ResultSnapshot, &c.CreatedAt, &result.Version)
		data = c
	}
	if err != nil {
		return host.Resource{}, readError(err)
	}
	result.Data, err = json.Marshal(data)
	return result, err
}

func readError(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return errs.New(errs.NotFound, "resource_not_found", "资源尚未登记")
	}
	return errs.Wrap(err, errs.Unavailable, "resource_read_failed", "资源登记读取失败")
}
