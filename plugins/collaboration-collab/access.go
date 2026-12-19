package collab

import (
	"context"
	"encoding/json"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
)

func requireID(value string, expected ids.Kind) error {
	kind, _, err := ids.Parse(value)
	if err != nil || kind != expected {
		return errs.New(errs.InvalidInput, "invalid_collab_reference", "协作引用的 ID 类型或格式无效").With("kind", string(expected))
	}
	return nil
}

// query 只解析宿主流水线返回的事实，调用参数不能替代此结果。
func (m *Module) query(ctx context.Context, name string, args any, target any) error {
	encoded, err := json.Marshal(args)
	if err != nil {
		return errs.Wrap(err, errs.Internal, "collab_query_failed", "协作查询参数无法编码")
	}
	result := m.call(ctx, op.Request{Name: name, Args: encoded})
	if result.Err != nil {
		return result.Err
	}
	encoded, err = json.Marshal(result.Data)
	if err == nil {
		err = json.Unmarshal(encoded, target)
	}
	if err != nil || string(encoded) == "null" {
		return errs.Wrap(err, errs.Precondition, "collab_fact_unavailable", "宿主未返回可核验的资源事实")
	}
	return nil
}

func (m *Module) localWorkspace(ctx context.Context, workspace string) error {
	if err := requireID(workspace, ids.KindWorkspace); err != nil {
		return err
	}
	var status struct {
		Workspace struct {
			ID             string `json:"id"`
			AuthorityNode  string `json:"authority_node"`
			AuthorityState string `json:"authority_state"`
			State          string `json:"state"`
		} `json:"workspace"`
	}
	if err := m.query(ctx, "workspace.status", map[string]string{"workspace": workspace}, &status); err != nil {
		return err
	}
	if m.resources == nil {
		return errs.New(errs.Unavailable, "resources_not_integrated", "协作操作需要可信资源读取能力")
	}
	resource, err := m.resources.Get(ctx, host.ResourceRef{Kind: "node", ID: status.Workspace.AuthorityNode, Workspace: workspace})
	if err != nil {
		return err
	}
	var node host.NodeData
	if err := json.Unmarshal(resource.Data, &node); err != nil {
		return errs.Wrap(err, errs.Unavailable, "node_fact_unavailable", "资源读取未返回有效的节点事实")
	}
	if status.Workspace.ID == workspace && status.Workspace.State == "active" && status.Workspace.AuthorityState == "online" && node.IsSelf && node.State == "trusted" && (node.Lifecycle == "long_term" || node.Lifecycle == "resident") {
		return nil
	}
	return errs.New(errs.Precondition, "local_authority_required", "当前仅支持在线本机权威 Workspace；远端写入与待交付尚未实现")
}

func (m *Module) sessionAccess(ctx context.Context, session, workspace string, active bool) error {
	binding, err := m.sessionBinding(ctx, session)
	if err != nil {
		return err
	}
	if workspace != "" && binding.Workspace != workspace {
		return errs.New(errs.PermissionDenied, "session_workspace_mismatch", "Session 不属于指定 Workspace")
	}
	if active && !binding.Active {
		return errs.New(errs.Precondition, "active_session_required", "更新计划需要活动的 Session")
	}
	return m.localWorkspace(ctx, binding.Workspace)
}

func (m *Module) sessionBinding(ctx context.Context, session string) (SessionBinding, error) {
	kind, _, err := ids.Parse(session)
	if err != nil || (kind != ids.KindThread && kind != ids.KindSession) {
		return SessionBinding{}, errs.New(errs.InvalidInput, "invalid_plan_session", "Session 必须是合法的 thr_ 或 ses_ ID")
	}
	if m.sessions == nil {
		return SessionBinding{}, errs.New(errs.Precondition, "session_relation_unavailable", "尚未装配可信的 Session 用户与 Workspace 关系校验")
	}
	return m.sessions(ctx, session)
}

func (m *Module) workFact(ctx context.Context, principal, work string) (host.WorkRecord, error) {
	if err := requireID(work, ids.KindWork); err != nil {
		return host.WorkRecord{}, err
	}
	var record host.WorkRecord
	if err := m.query(ctx, "work.status", map[string]string{"work": work}, &record); err != nil {
		return record, err
	}
	if string(record.ID) != work || record.Principal == "" {
		return record, errs.New(errs.Precondition, "work_fact_unavailable", "宿主未返回匹配的 Work 身份")
	}
	if record.Principal != principal {
		return record, errs.New(errs.PermissionDenied, "work_owner_required", "当前阶段仅允许访问本人 Work 的协作记录与证据")
	}
	return record, nil
}

func (m *Module) noteAccess(ctx context.Context, principal, scope, ref, session string) (string, error) {
	workspace := ""
	switch scope {
	case "personal":
		if ref != "" && ref != principal {
			return "", errs.New(errs.PermissionDenied, "personal_note_owner_required", "个人记录仅本人可访问")
		}
		ref = principal
	case "workspace":
		if err := m.localWorkspace(ctx, ref); err != nil {
			return "", err
		}
		workspace = ref
	case "work":
		record, err := m.workFact(ctx, principal, ref)
		if err != nil {
			return "", err
		}
		if err := m.localWorkspace(ctx, record.Workspace); err != nil {
			return "", err
		}
		workspace = record.Workspace
	case "session":
		if session != "" && session != ref {
			return "", errs.New(errs.InvalidInput, "session_scope_mismatch", "Session 范围与关联 Session 必须一致")
		}
		if err := m.sessionAccess(ctx, ref, "", false); err != nil {
			return "", err
		}
		return ref, nil
	default:
		return "", errs.New(errs.InvalidInput, "invalid_note_scope", "记录范围必须是 personal、workspace、session 或 work")
	}
	if session != "" {
		if err := m.sessionAccess(ctx, session, workspace, false); err != nil {
			return "", err
		}
	}
	return ref, nil
}
