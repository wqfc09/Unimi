package registry

import (
	"regexp"
	"sort"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/contract/manifest"
)

var pluginID = regexp.MustCompile(`^[a-z][a-z0-9]*(?:-[a-z0-9]+)*$`)
var major = regexp.MustCompile(`^[1-9][0-9]*$`)
var roleName = regexp.MustCompile(`^[a-z][a-z0-9_]*(?:\.[a-z][a-z0-9_]*)+$`)
var semver = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-((?:0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)(?:\.(?:0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*))*))?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$`)
var eventName = regexp.MustCompile(event.TypePattern)
var uiContributionID = regexp.MustCompile(`^[a-z][a-z0-9]*(?:\.[a-z0-9]+)+$`)
var uiRequirement = regexp.MustCompile(`^(?:[a-z][a-z0-9_.-]*@[1-9][0-9]*|capability:[a-z][a-z0-9_.-]*)$`)

var pluginCategories = map[manifest.PluginCategory]struct{}{
	manifest.CategorySecurity: {}, manifest.CategoryTransport: {}, manifest.CategoryRuntime: {},
	manifest.CategoryStorage: {}, manifest.CategoryModel: {}, manifest.CategoryCollaboration: {},
	manifest.CategoryUtility: {}, manifest.CategoryTest: {},
}

var pluginTiers = map[manifest.PluginTier]struct{}{
	manifest.TierL2: {}, manifest.TierL3: {}, manifest.TierTest: {},
}

func validRoleName(name string) bool {
	return name == "transport" || roleName.MatchString(name)
}

// ValidateManifests 静态校验插件声明与角色依赖，不创建存储或 Provision 插件。
func ValidateManifests(manifests []manifest.Manifest, roleProviders map[string]string) error {
	r := New(nil, nil, Options{RoleProviders: roleProviders})
	candidates := make(map[string]manifest.Manifest, len(manifests))
	for _, m := range manifests {
		if err := validateManifest(m); err != nil {
			return err
		}
		if _, exists := candidates[m.ID]; exists {
			return errs.New(errs.Conflict, "plugin_exists", "插件 ID 重复").With("plugin", m.ID)
		}
		candidates[m.ID] = m
	}
	_, failures := r.plan(candidates)
	if ids := sortedKeys(failures); len(ids) != 0 {
		return failures[ids[0]]
	}
	return nil
}

func validateManifest(m manifest.Manifest) error {
	if !pluginID.MatchString(m.ID) || !semver.MatchString(m.Version) {
		return errs.New(errs.InvalidInput, "invalid_manifest", "插件 ID 或版本格式无效")
	}
	if m.Contract != manifest.ContractMajor {
		return errs.New(errs.Precondition, "contract_version_mismatch", "插件契约主版本不匹配")
	}
	if m.Kind != manifest.Builtin {
		return errs.New(errs.Unavailable, "external_transport_not_ready", "外部插件传输尚未接入")
	}
	if m.Category != "" {
		if _, ok := pluginCategories[m.Category]; !ok {
			return errs.New(errs.InvalidInput, "invalid_plugin_category", "插件分类无效").With("category", m.Category)
		}
	}
	if m.Tier != "" {
		if _, ok := pluginTiers[m.Tier]; !ok {
			return errs.New(errs.InvalidInput, "invalid_plugin_tier", "插件层级无效").With("tier", m.Tier)
		}
		if m.Tier == manifest.TierTest && m.Category != manifest.CategoryTest {
			return errs.New(errs.InvalidInput, "test_plugin_category_mismatch", "测试插件必须归入 test 分类")
		}
	}
	for _, deps := range []map[string]string{m.Requires, m.Optional} {
		for role, version := range deps {
			if !validRoleName(role) || !major.MatchString(version) {
				return errs.New(errs.InvalidInput, "invalid_role_declaration", "角色名或角色主版本无效")
			}
		}
	}
	for role, provision := range m.Provides {
		if !knownRole(role) || provision.Version != "1" {
			return errs.New(errs.InvalidInput, "unsupported_role", "提供的角色或角色版本尚无公共接口")
		}
	}
	for _, names := range [][]string{m.Operations, m.Events} {
		seen := map[string]bool{}
		for _, name := range names {
			if !eventName.MatchString(name) {
				return errs.New(errs.InvalidInput, "invalid_declaration_name", "操作或事件名称无效")
			}
			if seen[name] {
				return errs.New(errs.Conflict, "duplicate_declaration", "操作或事件声明重复")
			}
			seen[name] = true
		}
	}
	if err := validateSecretRefs(m); err != nil {
		return err
	}
	for pattern, target := range m.Subscribes {
		if !event.ValidSubscriptionPattern(pattern) || !eventName.MatchString(target) {
			return errs.New(errs.InvalidInput, "invalid_subscription", "订阅模式或目标操作名称无效")
		}
	}
	for point, targets := range m.Contributes {
		if !manifest.ValidContributionPoint(point) {
			return errs.New(errs.InvalidInput, "invalid_contribution_point", "贡献点不在 Core 清单内").With("point", point)
		}
		if len(targets) == 0 || len(targets) > 2 {
			return errs.New(errs.InvalidInput, "invalid_contribution_count", "每个贡献点必须声明一至两个操作").With("point", point)
		}
		for _, target := range targets {
			if !eventName.MatchString(target) {
				return errs.New(errs.InvalidInput, "invalid_contribution_operation", "贡献点目标操作名称无效").With("operation", target)
			}
		}
	}
	if m.UI != nil {
		seen := map[string]bool{}
		for _, c := range m.UI.Contributions {
			if !uiContributionID.MatchString(c.ID) || seen[c.ID] {
				return errs.New(errs.InvalidInput, "invalid_ui_contribution", "UI 贡献 ID 必须唯一且为小写点分隔键").With("id", c.ID)
			}
			seen[c.ID] = true
			if c.Extension != "ui.page" && c.Extension != "ui.panel" && c.Extension != "ui.action" {
				return errs.New(errs.InvalidInput, "invalid_ui_extension", "UI 扩展点尚未注册").With("extension", c.Extension)
			}
			if c.Owner != m.ID || !pluginID.MatchString(c.Provider) || c.Entry == "" || c.Entry[0] == '/' {
				return errs.New(errs.InvalidInput, "invalid_ui_owner_or_entry", "UI owner/provider 或资源入口无效").With("id", c.ID)
			}
			for _, req := range c.Requires {
				if !uiRequirement.MatchString(req) {
					return errs.New(errs.InvalidInput, "invalid_ui_requirement", "UI 依赖必须是 role@major 或 capability:name").With("requirement", req)
				}
			}
			for _, conflict := range c.Conflicts {
				if !uiContributionID.MatchString(conflict) {
					return errs.New(errs.InvalidInput, "invalid_ui_conflict", "UI 冲突键无效").With("conflict", conflict)
				}
			}
		}
	}
	return validateAgent(m)
}

func (r *Registry) plan(candidates map[string]manifest.Manifest) ([]string, map[string]error) {
	all := map[string]manifest.Manifest{}
	r.mu.RLock()
	for id, item := range r.loaded {
		all[id] = item.host.manifest
	}
	r.mu.RUnlock()
	for id, m := range candidates {
		all[id] = m
	}
	deps := map[string]map[string]bool{}
	failures := map[string]error{}
	for id, m := range candidates {
		deps[id] = map[string]bool{}
		for _, declaration := range []struct {
			roles    map[string]string
			required bool
		}{{m.Requires, true}, {m.Optional, false}} {
			for role, version := range declaration.roles {
				providers := []string{}
				for provider, other := range all {
					if p, ok := other.Provides[role]; ok && p.Version == version {
						providers = append(providers, provider)
					}
				}
				if selected, ok := r.options.RoleProviders[role]; ok {
					found := false
					for _, provider := range providers {
						if provider == selected {
							found = true
							break
						}
					}
					if found {
						providers = []string{selected}
					} else {
						providers = nil
					}
				}
				if len(providers) == 0 && declaration.required {
					failures[id] = errs.New(errs.Precondition, "required_role_missing", "必需角色没有匹配的提供者").With("role", role)
				}
				for _, provider := range providers {
					if _, pending := candidates[provider]; pending {
						deps[id][provider] = true
					}
				}
			}
		}
	}
	checkAgentNames(all, candidates, failures)
	var order []string
	for len(deps) > 0 {
		ready := []string{}
		for id, required := range deps {
			if len(required) == 0 {
				ready = append(ready, id)
			}
		}
		if len(ready) == 0 {
			cycle := sortedKeys(deps)
			for _, id := range cycle {
				failures[id] = errs.New(errs.Precondition, "dependency_cycle", "插件角色依赖成环或依赖该环").With("plugins", cycle)
			}
			break
		}
		sort.Strings(ready)
		for _, id := range ready {
			order = append(order, id)
			delete(deps, id)
		}
		for _, required := range deps {
			for _, id := range ready {
				delete(required, id)
			}
		}
	}
	return order, failures
}

func (r *Registry) checkRequired(m manifest.Manifest) error {
	for role, version := range m.Requires {
		if err := r.dependencyReady(role, version); err != nil {
			return err
		}
	}
	return nil
}

func (r *Registry) dependencyReady(role, version string) error {
	refs, err := r.roleRefs(role, version)
	if err != nil {
		return err
	}
	if selected, ok := r.options.RoleProviders[role]; ok {
		for _, ref := range refs {
			if ref.Provider == selected {
				return nil
			}
		}
		return errs.New(errs.Precondition, "role_provider_missing", "配置指定的角色提供者没有就绪")
	}
	if len(refs) > 1 {
		r.mu.RLock()
		defer r.mu.RUnlock()
		for _, ref := range refs {
			if !r.loaded[ref.Provider].host.manifest.Provides[role].Multi {
				return errs.New(errs.Precondition, "role_provider_ambiguous", "单一角色存在多个提供者，需要配置选择")
			}
		}
	}
	return nil
}
