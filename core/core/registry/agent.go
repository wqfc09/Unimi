package registry

import (
	"regexp"
	"slices"
	"strings"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/manifest"
	"github.com/wqfc09/unimi/core/contract/op"
)

var agentID = regexp.MustCompile(`^[a-z][a-z0-9]*([._-][a-z0-9]+)*$`)

func validateAgent(m manifest.Manifest) error {
	if m.Agent == nil {
		return nil
	}
	skills := map[string]bool{}
	for _, skill := range m.Agent.Skills {
		if !agentID.MatchString(skill.ID) || strings.TrimSpace(skill.Summary) == "" || strings.TrimSpace(skill.Instructions) == "" {
			return errs.New(errs.InvalidInput, "invalid_agent_skill", "技能需要有效标识、摘要和说明").With("skill", skill.ID)
		}
		skills[skill.ID] = true
	}
	for _, tool := range m.Agent.Tools {
		if !slices.Contains(m.Operations, tool.Operation) {
			return errs.New(errs.InvalidInput, "agent_operation_not_declared", "工具必须引用本插件声明的操作").With("operation", tool.Operation)
		}
		if !agentID.MatchString(tool.Category) || (tool.Requires != "" && !agentID.MatchString(tool.Requires)) || (tool.Exposure != "basic" && tool.Exposure != "search") {
			return errs.New(errs.InvalidInput, "invalid_agent_tool", "工具分类、能力标识或交付方式无效").With("operation", tool.Operation)
		}
		if tool.Skill != "" && !skills[tool.Skill] {
			return errs.New(errs.InvalidInput, "agent_skill_missing", "工具引用的技能必须由本插件声明").With("skill", tool.Skill)
		}
	}
	return nil
}

// 同批冲突的插件都拒绝加载，已发布的插件保留原有名称。
func checkAgentNames(all, candidates map[string]manifest.Manifest, failures map[string]error) {
	tools, skills := map[string]string{}, map[string]string{}
	claim := func(owners map[string]string, name, id, reason string) {
		if owner, ok := owners[name]; ok {
			err := errs.New(errs.Conflict, reason, "工具外部名称或技能 ID 重复").With("name", name).With("plugins", []string{owner, id})
			for _, plugin := range []string{owner, id} {
				if _, pending := candidates[plugin]; pending {
					failures[plugin] = err
				}
			}
			return
		}
		owners[name] = id
	}
	for _, id := range sortedKeys(all) {
		a := all[id].Agent
		if a == nil {
			continue
		}
		for _, tool := range a.Tools {
			claim(tools, op.ExternalToolName(tool.Operation), id, "agent_tool_conflict")
		}
		for _, skill := range a.Skills {
			claim(skills, skill.ID, id, "agent_skill_conflict")
		}
	}
}

func (h *pluginHost) validateAgentOperations() error {
	if h.manifest.Agent == nil {
		return nil
	}
	for _, tool := range h.manifest.Agent.Tools {
		for _, def := range h.operations {
			if def.Name != tool.Operation {
				continue
			}
			if def.Visibility == op.VisInternal {
				return errs.New(errs.InvalidInput, "agent_operation_internal", "内部操作不能交付给 Agent").With("operation", def.Name)
			}
			nested := def.Mode == op.ModeSync && def.Idempotency != op.IdemKeyed
			if tool.Batch && !nested {
				return errs.New(errs.InvalidInput, "invalid_agent_batch", "批处理只支持无需幂等键的同步操作").With("operation", def.Name)
			}
			direct := def.Visibility == op.VisAlways && (def.Idempotency != op.IdemKeyed || def.Mode == op.ModeWork)
			if tool.Exposure == "search" && !nested || tool.Exposure == "basic" && !direct {
				return errs.New(errs.InvalidInput, "agent_exposure_unavailable", "操作无法通过声明的 Agent 入口调用").With("operation", def.Name)
			}
		}
	}
	return nil
}

// AgentManifests 从完成加载的快照取声明，调用方不能修改注册表。
func (r *Registry) AgentManifests() map[string]manifest.AgentManifest {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := map[string]manifest.AgentManifest{}
	for id, loaded := range r.loaded {
		if a := loaded.host.manifest.Agent; a != nil {
			out[id] = cloneAgent(*a)
		}
	}
	return out
}

func cloneAgent(a manifest.AgentManifest) manifest.AgentManifest {
	a.Skills = slices.Clone(a.Skills)
	a.Tools = slices.Clone(a.Tools)
	for i := range a.Tools {
		a.Tools[i].Tags = slices.Clone(a.Tools[i].Tags)
	}
	return a
}
