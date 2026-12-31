// Package cloud 管理外部 MCP 客户端与节点工作区的绑定和临时启用状态。
package cloud

import (
	"context"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/manifest"
	"github.com/wqfc09/unimi/core/contract/op"
)

const ID = "cloud-env"

type Config struct {
	Bindings []Binding `json:"bindings"`
}

type Binding struct {
	Adapter           Adapter `json:"adapter,omitempty"`
	AllowLinks        bool    `json:"allow_links,omitempty"`
	CUA               bool    `json:"cua,omitempty"`
	ID                string  `json:"id"`
	Client            string  `json:"client"`
	Node              string  `json:"node"`
	Workspace         string  `json:"workspace"`
	SSHUser           string  `json:"ssh_user"`
	IdentityFile      string  `json:"identity_file"`
	HostPublicKeyFile string  `json:"host_public_key_file"`
	PlaywrightNode    string  `json:"playwright_node,omitempty"`
	PlaywrightModule  string  `json:"playwright_module,omitempty"`
}

var oauthClient = regexp.MustCompile(`^oauth:[a-zA-Z0-9._~-]+$`)

func (c Config) Validate() error {
	seen := make(map[string]bool)
	for _, b := range c.Bindings {
		node, _, ne := ids.Parse(b.Node)
		workspace, _, we := ids.Parse(b.Workspace)
		client, _, ce := ids.Parse(b.Client)
		if strings.TrimSpace(b.ID) == "" || strings.TrimSpace(b.ID) != b.ID || seen[b.ID] || ne != nil || node != ids.KindNode || we != nil || workspace != ids.KindWorkspace || (!oauthClient.MatchString(b.Client) && (ce != nil || client != ids.KindClient)) {
			return errs.New(errs.InvalidInput, "cloud_binding_invalid", "需要唯一的绑定 ID、精确的客户端、节点和工作区标识")
		}
		seen[b.ID] = true
		if b.Profile() != Generic && b.Profile() != GeminiApp && b.Profile() != OpenAI {
			return errs.New(errs.InvalidInput, "cloud_adapter_invalid", "adapter 需要 generic、gemini-app 或 openai")
		}
		if b.AllowLinks && (b.Profile() != GeminiApp || !b.CUA) {
			return errs.New(errs.InvalidInput, "cloud_links_invalid", "图片链接仅适用于已配置桌面的 gemini-app 绑定")
		}
		if b.PlaywrightNode != "" || b.PlaywrightModule != "" {
			if b.SSHUser == "" || !filepath.IsAbs(b.PlaywrightNode) || !filepath.IsAbs(b.PlaywrightModule) || strings.ContainsAny(b.PlaywrightNode+b.PlaywrightModule, "\x00\r\n") {
				return errs.New(errs.InvalidInput, "cloud_browser_invalid", "浏览器工具需要 SSH 和执行节点上 Node 与 Playwright 模块的绝对路径")
			}
		}
		if b.CUA || b.SSHUser != "" || b.IdentityFile != "" || b.HostPublicKeyFile != "" {
			if strings.TrimSpace(b.SSHUser) == "" || !filepath.IsAbs(b.IdentityFile) || !filepath.IsAbs(b.HostPublicKeyFile) {
				return errs.New(errs.InvalidInput, "cloud_ssh_invalid", "SSH 需要独立账号及私钥、主机公钥的绝对路径")
			}
		}
	}
	return nil
}

type StatusInput struct{}
type SetInput struct {
	ID      string `json:"id"`
	Enabled bool   `json:"enabled"`
}
type InspectInput struct {
	ID string `json:"id"`
}
type AdminCancelInput struct {
	ID   string `json:"id"`
	Work string `json:"work"`
}
type ContextInput struct{}
type grant struct {
	ctx  context.Context
	stop context.CancelFunc
}
type grantKey struct{}

// Lifetime 独立于单次 HTTP 请求，绑定被暂停或插件关闭时终止。
func Lifetime(ctx context.Context) context.Context {
	g, _ := ctx.Value(grantKey{}).(*grant)
	if g == nil {
		return nil
	}
	return g.ctx
}

type Executor func(context.Context, Binding, string, any) (any, error)

type Module struct {
	Directory

	Config Config
	// 组装层只为站主管理入口返回空字符串。
	Caller  func(context.Context) string
	Execute Executor
	Admin   func(context.Context, Binding, any) (any, error)
	run     Executor
	Review  func(context.Context, Binding, string, any) error
	Sandbox func(Executor) Executor

	mu      sync.RWMutex
	enabled map[string]*grant
}

var operations = []op.Def{
	{Name: "env.context", Input: ContextInput{}, Summary: "查看当前客户端的环境绑定、启用状态和操作说明", Risk: op.RiskRead, Visibility: op.VisAlways},
	{Name: "env.search", Input: SearchInput{}, Summary: "按绑定、任务类别和关键词搜索可用工具与 Skill", Risk: op.RiskRead, Visibility: op.VisAlways},
	{Name: "env.describe", Input: DescribeInput{}, Summary: "按外部工具名读取参数、风险与执行方式", Risk: op.RiskRead, Visibility: op.VisAlways},
	{Name: "env.skill", Input: SkillInput{}, Summary: "获取当前绑定的一项技能说明及相关工具", Risk: op.RiskRead, Visibility: op.VisAlways},
	{Name: "env.invoke", Input: InvokeInput{}, Summary: "调用 env_search 发现的按需同步工具。只允许当前绑定的 search 操作", Risk: op.RiskExec, Visibility: op.VisAlways},
	{Name: "env.status", Input: StatusInput{}, Summary: "站主查看云环境绑定", Risk: op.RiskRead, Visibility: op.VisSearch},
	{Name: "env.inspect", Input: InspectInput{}, Summary: "站主查看指定绑定的工具、技能和未结束任务", Risk: op.RiskRead, Visibility: op.VisSearch},
	{Name: "env.admin_cancel", Input: AdminCancelInput{}, Summary: "站主请求取消指定绑定的未结束任务", Risk: op.RiskWrite, Visibility: op.VisSearch},
	{Name: "env.set", Input: SetInput{}, Summary: "站主启用或暂停指定绑定，服务重启后全部暂停", Risk: op.RiskWrite, Visibility: op.VisSearch},
}

func (*Module) Manifest() manifest.Manifest {
	a := &manifest.AgentManifest{Skills: []manifest.AgentSkill{{ID: "unimi-cloud", Summary: "发现授权环境并按需获取工具说明", Instructions: instructions}}}
	var names []string
	for _, d := range operations {
		names = append(names, d.Name)
		if d.Visibility == op.VisAlways {
			a.Tools = append(a.Tools, manifest.AgentTool{Operation: d.Name, Category: "environment", Skill: "unimi-cloud", Exposure: "basic"})
		}
	}
	return manifest.Manifest{ID: ID, Version: "0.1.0", Contract: manifest.ContractMajor, Kind: manifest.Builtin, Category: manifest.CategoryRuntime, Tier: manifest.TierL3, Operations: names, Agent: a,
		UI: &manifest.UIManifest{Contributions: []manifest.UIContribution{{ID: "cloud.settings", Extension: "ui.page", Owner: ID, Provider: ID, Entry: "CloudEnv.tsx"}}}}
}
func (*Module) Capabilities() []host.Capability {
	return []host.Capability{{Name: "cloud.settings", Ready: true}}
}
func (m *Module) Close(context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, g := range m.enabled {
		g.stop()
	}
	clear(m.enabled)
	return nil
}

func (m *Module) Provision(_ context.Context, h host.Host) error {
	if err := m.Config.Validate(); err != nil {
		return err
	}
	if m.Caller == nil || m.Execute == nil {
		return errs.New(errs.Precondition, "cloud_unavailable", "需要绑定云环境调用来源和执行器")
	}
	m.enabled = make(map[string]*grant)
	execute := m.Execute
	if m.Sandbox != nil {
		execute = m.Sandbox(execute)
	}
	m.run = execute
	for _, def := range operations {
		def.Mode = op.ModeSync
		def.Idempotency = op.IdemNone
		if def.Risk == op.RiskRead {
			def.Idempotency = op.IdemNatural
		}
		def.Handler = func(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
			if _, err := h.Principal(ctx); err != nil {
				return nil, err
			}
			client := m.Caller(ctx)
			switch def.Name {
			case "env.inspect", "env.admin_cancel":
				if client != "" || m.Admin == nil {
					return nil, denied()
				}
				var id string
				switch in := args.(type) {
				case InspectInput:
					id = in.ID
				case AdminCancelInput:
					id = in.ID
				}
				for _, b := range m.Config.Bindings {
					if b.ID == id {
						return m.Admin(ctx, b, args)
					}
				}
				return nil, errs.New(errs.NotFound, "cloud_binding_missing", "找不到指定的云环境绑定")
			case "env.set", "env.status":
				if client != "" {
					return nil, denied()
				}
				return m.manage(args)
			}
			if !m.HasClient(client) {
				return nil, denied()
			}
			return m.discover(ctx, h, client, args)
		}
		if err := h.RegisterOp(def); err != nil {
			return err
		}
	}
	return nil
}

func (m *Module) manage(args any) (any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if in, ok := args.(SetInput); ok {
		for _, b := range m.Config.Bindings {
			if b.ID == in.ID {
				g := m.enabled[b.ID]
				if in.Enabled && g == nil {
					lifetime, cancel := context.WithCancel(context.Background())
					m.enabled[b.ID] = &grant{lifetime, cancel}
				} else if !in.Enabled && g != nil {
					delete(m.enabled, b.ID)
					g.stop()
				}
				return m.status(""), nil
			}
		}
		return nil, errs.New(errs.NotFound, "cloud_binding_missing", "找不到指定的云环境绑定")
	}
	return m.status(""), nil
}

// Resolve 保留一次授权的身份。暂停后重新开启也不能复活旧批次。
func (m *Module) Resolve(ctx context.Context, id, name string) (context.Context, Binding, error) {
	b, ok := m.Binding(m.Caller(ctx), id)
	g := m.active(id)
	previous, _ := ctx.Value(grantKey{}).(*grant)
	if !ok || !m.Supports(b, name) || g == nil || g.ctx.Err() != nil || (previous != nil && previous != g) {
		return ctx, Binding{}, denied()
	}
	return context.WithValue(ctx, grantKey{}, g), b, nil
}

func (m *Module) Dispatch(ctx context.Context, name string, in host.BoundInput) (any, error) {
	ctx, b, err := m.Resolve(ctx, in.BindingID(), name)
	if err != nil {
		return nil, err
	}
	// 保留调用方和 Work 的取消信号，同时监听站主暂停。
	lifetime := Lifetime(ctx)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(lifetime, cancel)
	defer stop()
	if m.Review != nil {
		if err := m.Review(ctx, b, name, in); err != nil {
			return nil, err
		}
	}
	if lifetime.Err() != nil || ctx.Err() != nil {
		return nil, denied()
	}
	data, err := m.run(ctx, b, name, in)
	if lifetime.Err() != nil || ctx.Err() != nil {
		failure := errs.New(errs.UnknownOutcome, "execution_interrupted", "操作被中断，请先核对目标节点的实际结果")
		failure.SideEffect = errs.SideEffectPossible
		return nil, failure
	}
	return data, err
}

func denied() error {
	return errs.New(errs.PermissionDenied, "cloud_denied", "云环境未授权或已暂停")
}

// Enabled 只查询绑定的运行状态，不返回或创建授权。
func (m *Module) Enabled(id string) bool { return m.active(id) != nil }

func (m *Module) active(id string) *grant {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.enabled[id]
}

// 调用者持锁。状态只投影客户端可见的信息，排除账号和密钥路径。
func (m *Module) status(client string) map[string]any {
	bindings := []map[string]any{}
	for _, b := range m.Config.Bindings {
		if client != "" && b.Client != client {
			continue
		}
		bindings = append(bindings, map[string]any{"id": b.ID, "client": b.Client, "node": b.Node, "workspace": b.Workspace, "enabled": m.enabled[b.ID] != nil, "adapter": b.Profile(), "allow_links": b.AllowLinks, "cua": b.CUA, "ssh": b.SSHUser != "", "playwright": b.PlaywrightNode != ""})
	}
	return map[string]any{"bindings": bindings, "tools": m.Names(client), "sandbox": m.Sandbox != nil, "review": m.Review != nil}
}
