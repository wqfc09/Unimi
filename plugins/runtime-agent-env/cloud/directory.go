package cloud

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strings"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/manifest"
	"github.com/wqfc09/unimi/core/contract/op"
)

const instructions = "先用 env_context 选择已启用的绑定 id。多个候选时请用户确认。暂停时请站主开启。用 env_search 按类别或关键词查找能力，env_describe 读取参数，env_skill 读取用法。标为 search 的同步工具用 env_invoke 按名称调用。权限和目标可达性在执行时重查，结果不明时先核实，不要重复提交。"

type SearchInput struct {
	ID       string `json:"id" doc:"环境绑定 ID"`
	Category string `json:"category,omitempty" doc:"任务类别，省略时跨类别查找"`
	Query    string `json:"query,omitempty" max:"256" doc:"匹配工具名、插件、技能与标签，空格分隔多个关键词"`
}
type DescribeInput struct {
	ID   string `json:"id"`
	Tool string `json:"tool" doc:"env_search 返回的工具名"`
}
type SkillInput struct {
	ID    string `json:"id"`
	Skill string `json:"skill" doc:"技能 ID"`
}
type InvokeInput struct {
	ID   string         `json:"id"`
	Tool string         `json:"tool"`
	Args map[string]any `json:"args" doc:"按 env_describe 参数填写，自动注入当前绑定 id"`
}

func (i InvokeInput) BindingID() string { return i.ID }

type entry struct {
	manifest.AgentTool
	Plugin   string
	External string
}
type Directory struct {
	tools      map[string]entry
	references map[string]string
	skills     map[string]manifest.AgentSkill
}

// 只对插件声明的工具引用做替换，不处理用户参数、文件内容和执行结果。
var toolReference = regexp.MustCompile(`\b[a-z][a-z0-9_]*_[a-z0-9_]+\b`)

func externalName(t manifest.AgentTool) string {
	prefix := op.ExternalToolName(t.Category)
	if prefix == "environment" {
		prefix = "env"
	}
	_, verb, ok := strings.Cut(t.Operation, ".")
	if !ok {
		verb = t.Operation
	}
	verb = op.ExternalToolName(verb)
	if verb == prefix && prefix == "ssh" {
		verb = "exec"
	}
	return prefix + "_" + strings.TrimPrefix(verb, prefix+"_")
}

// Compose 在发布前核对旧名和分组名。不同来源不得共用一个可调用的名字。
func (m *Module) Compose(providers map[string]manifest.AgentManifest) error {
	dir := Directory{tools: make(map[string]entry), references: make(map[string]string), skills: make(map[string]manifest.AgentSkill)}
	owners := map[string]string{}
	for id, p := range providers {
		for _, t := range p.Tools {
			name := externalName(t)
			old := op.ExternalToolName(t.Operation)
			source := id + "::" + t.Operation
			for _, alias := range []string{name, old} {
				if owner, ok := owners[alias]; ok && owner != source {
					return errs.New(errs.Conflict, "agent_tool_conflict", "分组后的工具名称冲突").With("name", alias).With("sources", []string{owner, source})
				}
				owners[alias] = source
			}
			dir.references[old] = name
			dir.tools[t.Operation] = entry{t, id, name}
		}
	}
	for _, p := range providers {
		for _, s := range p.Skills {
			s.Instructions = toolReference.ReplaceAllStringFunc(s.Instructions, dir.ExternalName)
			dir.skills[s.ID] = s
		}
	}
	m.Directory = dir
	return nil
}

// ExternalName 仅投影内部 ID 和已有引用。外部输入须与当前公开名精确匹配。
func (m *Directory) ExternalName(operation string) string {
	if name, ok := m.references[operation]; ok {
		return name
	}
	if t, ok := m.tools[operation]; ok {
		return t.External
	}
	return operation
}

func (m *Module) HasClient(client string) bool {
	return slices.ContainsFunc(m.Config.Bindings, func(b Binding) bool { return client != "" && b.Client == client })
}
func (m *Module) Binding(client, id string) (Binding, bool) {
	for _, b := range m.Config.Bindings {
		if b.Client == client && b.ID == id {
			return b, true
		}
	}
	return Binding{}, false
}
func (m *Module) Supports(b Binding, name string) bool {
	t, ok := m.tools[name]
	if !ok {
		return false
	}
	switch t.Requires {
	case "":
		return true
	case "ssh":
		return b.SSHUser != ""
	case "playwright":
		return b.PlaywrightNode != ""
	case "cua":
		return b.CUA
	}
	return false
}
func (m *Module) Allows(client, name string) bool {
	for _, b := range m.Config.Bindings {
		if b.Client == client && m.Supports(b, name) {
			return true
		}
	}
	return false
}
func (m *Module) Declared(name string) bool { _, ok := m.tools[name]; return ok }
func (m *Module) Basic(name string) bool    { return m.tools[name].Exposure == "basic" }
func (m *Module) Names(client string) []string {
	out := []string{}
	for name := range m.tools {
		for _, b := range m.Config.Bindings {
			if (client == "" || b.Client == client) && m.Supports(b, name) {
				out = append(out, m.ExternalName(name))
				break
			}
		}
	}
	slices.Sort(out)
	return out
}
func (m *Module) BatchTool(ctx context.Context, id, external string) (string, bool) {
	b, ok := m.Binding(m.Caller(ctx), id)
	if !ok {
		return "", false
	}
	for name, t := range m.tools {
		if t.Batch && t.External == external && m.Supports(b, name) {
			return name, true
		}
	}
	return "", false
}

// 每次发现与 Core 已按身份核权的目录取交集，避免把别的绑定的说明或参数带进来。
type Tool struct {
	Name     string  `json:"name"`
	Plugin   string  `json:"plugin"`
	Category string  `json:"category"`
	Skill    string  `json:"skill,omitempty"`
	Exposure string  `json:"exposure"`
	Batch    bool    `json:"batch"`
	Summary  string  `json:"summary"`
	Risk     op.Risk `json:"risk"`
	Mode     op.Mode `json:"mode"`
}

func (m *Module) Skills(client string, descs []op.Description) []manifest.AgentSkill {
	visible := map[string]bool{}
	for _, d := range descs {
		if m.Allows(client, d.Name) {
			visible[m.tools[d.Name].Skill] = true
		}
	}
	out := []manifest.AgentSkill{}
	for id, s := range m.skills {
		if visible[id] {
			out = append(out, s)
		}
	}
	slices.SortFunc(out, func(a, b manifest.AgentSkill) int { return strings.Compare(a.ID, b.ID) })
	return out
}
func (m *Module) discover(ctx context.Context, h host.Host, client string, args any) (any, error) {
	var filter SearchInput
	switch in := args.(type) {
	case SearchInput:
		filter = in
	case SkillInput:
		filter.ID = in.ID
	case DescribeInput:
		filter.ID = in.ID
	case InvokeInput:
		filter.ID = in.ID
	}
	b, ok := m.Binding(client, filter.ID)
	if _, all := args.(ContextInput); !all && !ok {
		return nil, denied()
	}
	result := h.Call(ctx, op.Request{Name: "tools.search", Args: json.RawMessage("{}")})
	if result.Err != nil {
		return nil, result.Err
	}
	descs, ok := result.Data.([]op.Description)
	if !ok {
		return nil, errs.New(errs.Internal, "invalid_catalog", "工具目录无法读取")
	}
	tools := []Tool{}
	groups := map[string][]string{}
	names := []string{}
	for _, d := range descs {
		t, exists := m.tools[d.Name]
		if !exists || !m.Allows(client, d.Name) || filter.ID != "" && !m.Supports(b, d.Name) {
			continue
		}
		external := t.External
		switch in := args.(type) {
		case ContextInput:
			groups[t.Category] = append(groups[t.Category], external)
			names = append(names, external)
		case DescribeInput:
			if in.Tool == external {
				d.Name, d.ExternalName = external, external
				if d.Idempotency == op.IdemKeyed {
					d.InputSchema = op.KeyedToolSchema(d.InputSchema)
				}
				return d, nil
			}
		case SkillInput:
			if t.Skill != "" && t.Skill == in.Skill {
				names = append(names, external)
			}
		case SearchInput:
			if filter.Category != "" && filter.Category != t.Category {
				continue
			}
			haystack := strings.ToLower(strings.Join([]string{external, t.Category, t.Skill, t.Plugin, d.Summary, strings.Join(t.Tags, " "), m.skills[t.Skill].Summary}, " "))
			if slices.ContainsFunc(strings.Fields(strings.ToLower(filter.Query)), func(term string) bool { return !strings.Contains(haystack, term) }) {
				continue
			}
			tools = append(tools, Tool{external, t.Plugin, t.Category, t.Skill, t.Exposure, t.Batch, d.Summary, d.Risk, d.Mode})
		case InvokeInput:
			if in.Tool != external || t.Exposure != "search" || d.Mode != op.ModeSync || d.Idempotency == op.IdemKeyed {
				continue
			}
			bound, _, err := m.Resolve(ctx, in.ID, d.Name)
			if err != nil {
				return nil, err
			}
			for key := range in.Args {
				if strings.EqualFold(key, "id") {
					return nil, errs.New(errs.InvalidInput, "nested_binding", "请仅在外层指定绑定")
				}
			}
			if in.Args == nil {
				in.Args = map[string]any{}
			}
			in.Args["id"] = in.ID
			raw, err := json.Marshal(in.Args)
			if err != nil {
				return nil, err
			}
			r := h.Call(bound, op.Request{Name: d.Name, Args: raw})
			if r.Err != nil {
				return nil, r.Err
			}
			return r.Data, nil
		}
	}
	switch in := args.(type) {
	case ContextInput:
		m.mu.RLock()
		defer m.mu.RUnlock()
		data := m.status(client)
		data["categories"], data["tools"], data["instructions"] = groups, names, instructions
		return data, nil
	case SkillInput:
		if len(names) > 0 {
			return map[string]any{"skill": m.skills[in.Skill], "tools": names}, nil
		}
	case SearchInput:
		return tools, nil
	}
	return nil, errs.New(errs.NotFound, "agent_capability_missing", "当前绑定没有这项能力")
}

// AdminDirectory 展示绑定配置的能力，包含暂时停用的绑定。真实执行仍需按原客户端核权。
func (m *Module) AdminDirectory(b Binding, describe func(string, string) (op.Description, error)) (map[string]any, error) {
	type adminTool struct {
		Tool
		InputSchema map[string]any `json:"input_schema"`
	}
	tools := []adminTool{}
	var descs []op.Description
	for name, t := range m.tools {
		if !m.Supports(b, name) {
			continue
		}
		d, err := describe(t.Plugin, name)
		if err != nil {
			return nil, err
		}
		descs = append(descs, d)
		if d.Idempotency == op.IdemKeyed {
			d.InputSchema = op.KeyedToolSchema(d.InputSchema)
		}
		tools = append(tools, adminTool{Tool{t.External, t.Plugin, t.Category, t.Skill, t.Exposure, t.Batch, d.Summary, d.Risk, d.Mode}, d.InputSchema})
	}
	slices.SortFunc(tools, func(a, b adminTool) int { return strings.Compare(a.Name, b.Name) })
	return map[string]any{"tools": tools, "skills": m.Skills(b.Client, descs)}, nil
}
