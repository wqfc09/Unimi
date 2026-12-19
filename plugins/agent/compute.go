package agent

import (
	"context"
	"strings"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/slots"
)

func computeMode(raw, requested string) (slots.ComputeMode, error) {
	value := slots.ComputeMode(strings.TrimSpace(raw))
	if value == "" {
		if strings.TrimSpace(requested) != "" {
			return slots.ModeExplicit, nil
		}
		return slots.ModeAuto, nil
	}
	if !value.Valid() {
		return "", errs.New(errs.InvalidInput, "compute_mode_invalid", "算力选择模式必须是 auto、explicit 或 agent")
	}
	if value == slots.ModeAuto && strings.TrimSpace(requested) != "" {
		return "", errs.New(errs.InvalidInput, "compute_node_requires_explicit", "auto 算力模式不能同时指定节点")
	}
	if value == slots.ModeAgent && strings.TrimSpace(requested) != "" {
		return "", errs.New(errs.InvalidInput, "compute_node_conflict", "agent 算力模式当前没有允许绕过候选选择的节点提示字段")
	}
	if value == slots.ModeExplicit && strings.TrimSpace(requested) == "" {
		return "", errs.New(errs.InvalidInput, "compute_node_required", "explicit 算力模式需要请求节点")
	}
	return value, nil
}

func (m *Module) selectCompute(ctx context.Context, in ComputeSelectionInput) (ComputeSelectionResult, error) {
	if m.config.ComputeSelector != nil {
		result, err := m.config.ComputeSelector(ctx, in)
		if err != nil {
			return result, err
		}
		if err := validateComputeSelection(in, result); err != nil {
			return ComputeSelectionResult{}, err
		}
		return result, nil
	}

	// 当前宿主只提供与 Instance 同 Node 的 legacy 执行路径。保留完整
	// 检查结果，跨 Node 路径明确 unavailable，不把 Node 当 Compute。
	nodes := in.CandidateNodes
	var candidates []slots.Candidate
	seen := make(map[string]struct{}, len(nodes))
	for _, node := range nodes {
		node = strings.TrimSpace(node)
		if node == "" {
			continue
		}
		if _, ok := seen[node]; ok {
			continue
		}
		seen[node] = struct{}{}
		candidate := coreCandidate(in, node)
		if node != in.InstanceNode {
			candidate.Reason = "cross_node_compute_unavailable"
		}
		candidates = append(candidates, candidate)
	}
	record := slots.SelectionRecord{
		Slot:          "compute",
		Mode:          in.Mode,
		RequestedNode: in.RequestedNode,
		Candidates:    candidates,
		Rule:          "legacy_local_only",
		Cost:          "local",
	}
	if in.Mode == slots.ModeAuto {
		for _, candidate := range candidates {
			if candidate.Capability && candidate.Authorized && candidate.Healthy && candidate.Credentials && candidate.Replica {
				record.SelectedNode = candidate.Node
				return ComputeSelectionResult{Node: candidate.Node, Record: record}, nil
			}
		}
		return ComputeSelectionResult{Record: record}, capabilityUnavailable("compute_node_unavailable", "auto 算力选择没有可用节点")
	}
	if in.Mode == slots.ModeAgent && in.RequestedNode == "" {
		record.Rule = "agent_authorized_candidates"
	}
	for _, candidate := range candidates {
		if strings.TrimSpace(in.RequestedNode) != "" && candidate.Node != strings.TrimSpace(in.RequestedNode) {
			continue
		}
		if candidate.Capability && candidate.Authorized && candidate.Healthy && candidate.Credentials && candidate.Replica {
			record.SelectedNode = candidate.Node
			return ComputeSelectionResult{Node: candidate.Node, Record: record}, nil
		}
		if strings.TrimSpace(in.RequestedNode) != "" {
			return ComputeSelectionResult{Record: record}, capabilityUnavailable("capability_unavailable", "请求节点未通过算力能力、授权、健康、凭据或副本检查")
		}
	}
	if strings.TrimSpace(in.RequestedNode) == "" {
		return ComputeSelectionResult{Record: record}, capabilityUnavailable("capability_unavailable", "agent 算力模式没有通过检查的授权候选节点")
	}
	return ComputeSelectionResult{Record: record}, capabilityUnavailable("capability_unavailable", "请求节点不在可信算力候选集合内")
}

func containsNode(nodes []string, wanted string) bool {
	for _, node := range nodes {
		if strings.TrimSpace(node) == wanted {
			return true
		}
	}
	return false
}

func (m *Module) configuredComputeNodes() []string {
	seen := make(map[string]struct{}, len(m.config.ComputeNodes))
	var nodes []string
	for _, configured := range m.config.ComputeNodes {
		node := strings.TrimSpace(configured)
		if node == "" {
			continue
		}
		if _, ok := seen[node]; ok {
			continue
		}
		seen[node] = struct{}{}
		nodes = append(nodes, node)
	}
	return nodes
}

func (m *Module) configuredStorageNodes() []string {
	seen := make(map[string]struct{}, len(m.config.StorageNodes))
	var nodes []string
	for _, configured := range m.config.StorageNodes {
		node := strings.TrimSpace(configured)
		if node == "" {
			continue
		}
		if _, ok := seen[node]; ok {
			continue
		}
		seen[node] = struct{}{}
		nodes = append(nodes, node)
	}
	return nodes
}

func validateComputeSelection(in ComputeSelectionInput, result ComputeSelectionResult) error {
	if len(in.CandidateNodes) == 0 || len(in.AuthorizedNodes) == 0 {
		return errs.New(errs.Unavailable, "capability_unavailable", "当前没有可信声明的 Compute 候选或授权节点")
	}
	if strings.TrimSpace(result.Node) == "" || result.Record.Slot != "compute" || result.Record.Mode != in.Mode || result.Record.SelectedNode != result.Node {
		return errs.New(errs.Precondition, "compute_selection_invalid", "可信算力选择器返回的槽位记录不完整")
	}
	if strings.TrimSpace(result.Record.RequestedNode) != strings.TrimSpace(in.RequestedNode) || strings.TrimSpace(result.Record.Rule) == "" || strings.TrimSpace(result.Record.Cost) == "" {
		return errs.New(errs.Precondition, "compute_selection_invalid", "可信算力选择器返回的选择依据不完整")
	}
	if (in.Mode == slots.ModeExplicit || in.Mode == slots.ModeAgent && strings.TrimSpace(in.RequestedNode) != "") && result.Node != in.RequestedNode {
		return errs.New(errs.PermissionDenied, "compute_selection_outside_request", "算力选择器不能改派 explicit 或 agent 请求的节点")
	}
	if len(in.CandidateNodes) > 0 && !containsNode(in.CandidateNodes, result.Node) {
		return errs.New(errs.PermissionDenied, "compute_selection_outside_candidates", "算力选择器不能选择未登记的节点")
	}
	if len(in.AuthorizedNodes) > 0 && !containsNode(in.AuthorizedNodes, result.Node) {
		return errs.New(errs.PermissionDenied, "compute_selection_unauthorized", "算力选择器不能越过身份授权的节点集合")
	}
	selected := false
	for _, candidate := range result.Record.Candidates {
		if len(in.CandidateNodes) > 0 && !containsNode(in.CandidateNodes, candidate.Node) {
			return errs.New(errs.PermissionDenied, "compute_selection_outside_candidates", "选择记录包含未登记的节点")
		}
		expected := coreCandidate(in, candidate.Node)
		if candidate.Capability != expected.Capability || candidate.Authorized != expected.Authorized || candidate.Healthy != expected.Healthy || candidate.Credentials != expected.Credentials || candidate.Replica != expected.Replica || candidate.Reason != expected.Reason {
			return errs.New(errs.Precondition, "compute_selection_unverified", "选择记录不能覆盖 Core 的能力、授权、健康、凭据或副本检查")
		}
		if candidate.Node == result.Node {
			selected = true
			if !candidate.Capability || !candidate.Authorized || !candidate.Healthy || !candidate.Credentials || !candidate.Replica {
				return errs.New(errs.Unavailable, "compute_node_unavailable", "选中的节点未通过算力选择检查")
			}
		}
	}
	if selected {
		return nil
	}
	return errs.New(errs.Precondition, "compute_selection_invalid", "选择记录没有包含选中的节点")
}

func coreCandidate(in ComputeSelectionInput, node string) slots.Candidate {
	candidate := slots.Candidate{
		Node:        node,
		Capability:  containsNode(in.CandidateNodes, node),
		Authorized:  containsNode(in.AuthorizedNodes, node),
		Healthy:     node == in.InstanceNode && in.RuntimeReady && in.SandboxReady,
		Credentials: node == in.InstanceNode && in.RuntimeReady,
		Replica:     node == in.StorageNode && strings.TrimSpace(in.StorageNode) != "",
	}
	if !candidate.Capability {
		candidate.Reason = "compute_capability_unavailable"
	} else if !candidate.Authorized {
		candidate.Reason = "node_not_authorized"
	} else if !candidate.Healthy {
		candidate.Reason = "runtime_or_sandbox_unhealthy"
	} else if !candidate.Credentials {
		candidate.Reason = "runtime_credentials_unavailable"
	} else if !candidate.Replica {
		candidate.Reason = "replica_unreachable"
	} else {
		candidate.Reason = "selected"
	}
	if node != in.InstanceNode {
		candidate.Reason = "cross_node_compute_unavailable"
	}
	return candidate
}

func capabilityUnavailable(reason, message string) error {
	return errs.New(errs.Unavailable, reason, message)
}

func computeSelectionJSON(record *slots.SelectionRecord) string {
	if record == nil {
		return "[]"
	}
	return encode([]slots.SelectionRecord{*record})
}
