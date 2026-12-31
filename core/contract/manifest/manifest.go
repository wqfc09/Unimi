// Package manifest 定义插件的静态声明与角色版本。
package manifest

import "encoding/json"

// PluginCategory groups a provider or feature for composition and UI display.
// The value is descriptive metadata; role contracts remain authoritative.
type PluginCategory string

const (
	CategorySecurity      PluginCategory = "security"
	CategoryTransport     PluginCategory = "transport"
	CategoryRuntime       PluginCategory = "runtime"
	CategoryStorage       PluginCategory = "storage"
	CategoryModel         PluginCategory = "model"
	CategoryCollaboration PluginCategory = "collaboration"
	CategoryUtility       PluginCategory = "utility"
	CategoryTest          PluginCategory = "test"
)

// PluginTier identifies the architectural layer a plugin belongs to.
// Core itself is not represented by a plugin manifest.
type PluginTier string

const (
	TierL2   PluginTier = "l2"
	TierL3   PluginTier = "l3"
	TierTest PluginTier = "test"
)

// ContractMajor 是当前可加载的契约主版本；冻结状态以阶段验收记录为准。
const ContractMajor = "1"

// Kind 是内置或外部插件类型。
type Kind string

const (
	Builtin  Kind = "builtin"  // 内置插件。
	External Kind = "external" // 独立进程插件。
)

// ContributionPoint is a fixed Core lifecycle moment at which a plugin may
// provide an internal operation. The set is intentionally closed so a plugin
// cannot invent a callback that the Core does not own.
type ContributionPoint string

const (
	ContributionBrief            ContributionPoint = "brief"
	ContributionCheckoutImport   ContributionPoint = "checkout_import"
	ContributionCheckpointExport ContributionPoint = "checkpoint_export"
	ContributionFileHint         ContributionPoint = "file_hint"
	ContributionSubmitCheck      ContributionPoint = "submit_check"
	ContributionFrontend         ContributionPoint = "frontend"
)

var contributionPoints = map[ContributionPoint]struct{}{
	ContributionBrief:            {},
	ContributionCheckoutImport:   {},
	ContributionCheckpointExport: {},
	ContributionFileHint:         {},
	ContributionSubmitCheck:      {},
	ContributionFrontend:         {},
}

// ValidContributionPoint reports whether point belongs to the closed list.
func ValidContributionPoint(point string) bool {
	_, ok := contributionPoints[ContributionPoint(point)]
	return ok
}

// Manifest 声明加载约束；registry 校验失败返回 precondition 或 conflict。
type Manifest struct {
	ID         string               `json:"id"`
	Version    string               `json:"version"`
	Contract   string               `json:"contract"`
	Kind       Kind                 `json:"kind"`
	Label      string               `json:"label,omitempty"`
	Category   PluginCategory       `json:"category,omitempty"`
	Tier       PluginTier           `json:"tier,omitempty"`
	Requires   map[string]string    `json:"requires,omitempty"`
	Optional   map[string]string    `json:"optional,omitempty"`
	Provides   map[string]Provision `json:"provides,omitempty"`
	Operations []string             `json:"operations,omitempty"`
	Events     []string             `json:"events,omitempty"`
	// Subscribes maps an event type or prefix to an internal operation in this plugin.
	Subscribes map[string]string `json:"subscribes,omitempty"`
	// Contributes maps a fixed Core lifecycle moment to ordered internal operations.
	// Core invokes at most two operations for each point, in this declared order.
	Contributes map[string][]string `json:"contributes,omitempty"`
	Agent       *AgentManifest      `json:"agent,omitempty"`
	// UI declares static resources consumed by the host frontend. It never
	// grants authorization or performs an operation by itself.
	UI *UIManifest `json:"ui,omitempty"`
	// SecretRefs 只声明允许读取的精确 secret:// 引用，不含通配符或秘密值。
	SecretRefs []string        `json:"secret_refs,omitempty"`
	Config     string          `json:"config,omitempty"`
	Platforms  []string        `json:"platforms,omitempty"`
	Profiles   []string        `json:"profiles,omitempty"`
	External   *ExternalConfig `json:"external"`
}

// AgentManifest 声明插件交付的工具和技能，操作元数据与权限由注册信息决定。
type AgentManifest struct {
	Tools  []AgentTool  `json:"tools,omitempty"`
	Skills []AgentSkill `json:"skills,omitempty"`
}

type AgentTool struct {
	Operation string   `json:"operation"`
	Category  string   `json:"category"`
	Skill     string   `json:"skill,omitempty"`
	Tags      []string `json:"tags,omitempty"`
	Requires  string   `json:"requires,omitempty"`
	Exposure  string   `json:"exposure"`
	Batch     bool     `json:"batch,omitempty"`
}

type AgentSkill struct {
	ID           string `json:"id"`
	Summary      string `json:"summary"`
	Instructions string `json:"instructions"`
}

// UIManifest is deliberately metadata-only. The host resolves the entry from
// the plugin package; external URLs and commands are not valid entries.
type UIManifest struct {
	Contributions []UIContribution `json:"contributions,omitempty"`
}

type UIContribution struct {
	ID        string            `json:"id"`
	Extension string            `json:"extension"`
	Owner     string            `json:"owner"`
	Provider  string            `json:"provider"`
	Entry     string            `json:"entry"`
	Requires  []string          `json:"requires,omitempty"`
	Conflicts []string          `json:"conflicts,omitempty"`
	Metadata  map[string]string `json:"metadata,omitempty"`
}

// ExternalConfig 定义外部进程启动命令及传输方式。
type ExternalConfig struct {
	Command   []string `json:"command"`
	Transport string   `json:"transport"`
}

// Provision 支持角色主版本字符串，或带 multi 标记的对象声明。
type Provision struct {
	Version string `json:"version"`
	Multi   bool   `json:"multi,omitempty"`
}

// MarshalJSON 将单实例角色写为版本字符串，多实例角色写为对象。
func (p Provision) MarshalJSON() ([]byte, error) {
	if !p.Multi {
		return json.Marshal(p.Version)
	}
	type wire Provision
	return json.Marshal(wire(p))
}

// UnmarshalJSON 接受版本字符串或对象，忽略对象中的未知字段；类型错误由 JSON 解码器返回。
func (p *Provision) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		p.Multi = false
		return json.Unmarshal(b, &p.Version)
	}
	type wire Provision
	var v wire
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	*p = Provision(v)
	return nil
}
