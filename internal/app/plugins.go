package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/manifest"
	"github.com/wqfc09/unimi/core/contract/roles/secret"
	"github.com/wqfc09/unimi/core/contract/roles/snapshot"
	"github.com/wqfc09/unimi/core/core/authz"
	coreNodekey "github.com/wqfc09/unimi/core/core/authz/nodekey"
	"github.com/wqfc09/unimi/core/core/config"
	"github.com/wqfc09/unimi/core/core/registry"
	"github.com/wqfc09/unimi/core/core/resource/peer"
	"github.com/wqfc09/unimi/core/core/store"
	"github.com/wqfc09/unimi/plugins/agent"
	"github.com/wqfc09/unimi/plugins/collaboration-collab"
	computeruse "github.com/wqfc09/unimi/plugins/computer-use"
	"github.com/wqfc09/unimi/plugins/development"
	execplugin "github.com/wqfc09/unimi/plugins/execution-exec"
	"github.com/wqfc09/unimi/plugins/filesystem-files"
	"github.com/wqfc09/unimi/plugins/identity-keynode"
	"github.com/wqfc09/unimi/plugins/model-magpie"
	agentenv "github.com/wqfc09/unimi/plugins/runtime-agent-env"
	"github.com/wqfc09/unimi/plugins/runtime-agent-env/cloud"
	"github.com/wqfc09/unimi/plugins/sandbox"
	"github.com/wqfc09/unimi/plugins/storage-restic"
	"github.com/wqfc09/unimi/plugins/testing-echo"
)

func availablePluginManifests() map[string]manifest.Manifest {
	resticManifest := (&restic.Store{}).Manifest()
	resticManifest.ID = "restic"
	magpieManifest := (&magpie.Module{}).Manifest()
	magpieManifest.SecretRefs = nil
	return map[string]manifest.Manifest{
		cloud.ID:         (&cloud.Module{}).Manifest(),
		development.ID:   (&development.Module{}).Manifest(),
		"files":          (&files.Module{}).Manifest(),
		computeruse.ID:   (&computeruse.Module{}).Manifest(),
		"exec":           (&execplugin.Module{}).Manifest(),
		"echo":           (&echo.Module{}).Manifest(),
		"collab":         (&collab.Module{}).Manifest(),
		"keynode":        (&keynode.Module{}).Manifest(),
		"keynode-client": (&keynode.RemoteModule{}).Manifest(),
		"restic":         resticManifest,
		"magpie":         magpieManifest,
		"sandbox":        (&sandbox.LinuxModule{}).Manifest(),
		"agent-env":      (&agentApplication{Module: &agentenv.Module{}}).Manifest(),
		"agent":          (&agent.Module{}).Manifest(),
	}
}

func selectedPluginIDs(values config.Values, workspace string, demo bool) []string {
	if values.Plugins.Enabled != nil {
		selected := make([]string, len(values.Plugins.Enabled))
		copy(selected, values.Plugins.Enabled)
		return selected
	}
	var selected []string
	if workspace != "" {
		selected = append(selected, "files", "exec")
	}
	if demo {
		selected = append(selected, "echo")
	}
	return selected
}

func validateParameterSelection(values config.Values, enabled []string, parameters pluginParameters) error {
	for id := range values.Plugin {
		if !slices.Contains(enabled, id) {
			return errs.New(errs.InvalidInput, "plugin_parameters_not_enabled", "插件参数必须属于已启用的插件").With("plugin", id)
		}
	}
	for _, id := range enabled {
		required := false
		switch id {
		case cloud.ID:
			required = parameters.cloud != nil
			if required {
				for _, b := range parameters.cloud.Bindings {
					if b.Node == values.Node.ID || parameters.development != nil && parameters.development.Client == b.Client {
						return errs.New(errs.InvalidInput, "cloud_binding_conflict", "云端环境需要独立的远程节点，客户端不能同时绑定待审开发插件")
					}
				}
			}
		case development.ID:
			required = parameters.development != nil
			if required && parameters.development.Node == values.Node.ID {
				return errs.New(errs.InvalidInput, "development_remote_required", "开发插件只连接另一个节点")
			}
		case computeruse.ID:
			required = len(parameters.desktopApps) > 0
		case "keynode":
			required = parameters.keynodeDirectory != nil
		case "keynode-client":
			required = parameters.keynodeClient != nil
		case "restic":
			required = parameters.restic != nil
		case "magpie":
			required = parameters.magpie != nil
		case "sandbox":
			required = parameters.sandbox != nil
		case "agent-env":
			required = parameters.agentEnv != nil
		default:
			continue
		}
		if !required {
			return errs.New(errs.InvalidInput, "plugin_parameters_required", "启用的本机提供者需要完整参数对象").With("plugin", id)
		}
	}
	if slices.Contains(enabled, "agent") || slices.Contains(enabled, "agent-env") {
		for _, id := range []string{"agent", "agent-env", "sandbox", "files", "restic", "magpie", "collab"} {
			if !slices.Contains(enabled, id) {
				return errs.New(errs.InvalidInput, "agent_plugin_missing", "当前Agent主线需要完整提供者组合").With("plugin", id)
			}
		}
		if values.Roles[snapshot.Role] != "" && values.Roles[snapshot.Role] != "restic" {
			return errs.New(errs.InvalidInput, "agent_snapshot_provider_invalid", "当前Agent私有副本使用配置中的restic提供者")
		}
	}
	if slices.Contains(enabled, "keynode") && slices.Contains(enabled, "keynode-client") {
		return errs.New(errs.InvalidInput, "keynode_providers_conflict", "主密钥节点与普通节点密钥客户端不能同时启用")
	}
	if parameters.keynodeClient != nil && values.Roles[secret.Role] != "keynode-client" {
		return errs.New(errs.InvalidInput, "remote_secret_provider_not_selected", "启用远端密钥客户端时必须选择它作为 secret.backend")
	}
	return nil
}

func validateRemoteKeynodePrimary(remote *keynodeClientConfig, node string) error {
	if remote != nil && (node == "" || remote.primaryNode == node) {
		return errs.New(errs.InvalidInput, "keynode_primary_node_local", "远端秘密提供者必须指向另一台主密钥节点")
	}
	return nil
}

func keynodeDirectoryWithinWorkspace(directory, workspace string) (bool, error) {
	workspacePath, err := filepath.Abs(workspace)
	if err != nil {
		return false, err
	}
	workspacePath, err = filepath.EvalSymlinks(workspacePath)
	if err != nil {
		return false, err
	}
	workspaceInfo, err := os.Stat(workspacePath)
	if err != nil {
		return false, err
	}

	directoryPath, err := filepath.Abs(directory)
	if err != nil {
		return false, err
	}
	directoryPath = filepath.Clean(directoryPath)
	missing := []string{}
	var existing string
	for {
		resolved, err := filepath.EvalSymlinks(directoryPath)
		if err == nil {
			existing = resolved
			directoryPath = filepath.Join(resolved, filepath.Join(missing...))
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
		parent := filepath.Dir(directoryPath)
		if parent == directoryPath {
			return false, err
		}
		missing = append([]string{filepath.Base(directoryPath)}, missing...)
		directoryPath = parent
	}

	relative, err := filepath.Rel(workspacePath, directoryPath)
	if err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return true, nil
	}
	for ancestor := existing; ; ancestor = filepath.Dir(ancestor) {
		info, err := os.Stat(ancestor)
		if err != nil {
			return false, err
		}
		if os.SameFile(workspaceInfo, info) {
			return true, nil
		}
		parent := filepath.Dir(ancestor)
		if parent == ancestor {
			break
		}
	}
	return false, nil
}

// validatePlugins 只解析非秘密参数与静态声明，不打开插件资源。
func validatePlugins(values config.Values, workspace string) error {
	parameters, err := parsePluginParameters(values.Plugin)
	if err != nil {
		return err
	}
	enabled := selectedPluginIDs(values, workspace, false)
	available := availablePluginManifests()
	manifests := make([]manifest.Manifest, 0, len(enabled))
	for _, id := range enabled {
		pluginManifest, ok := available[id]
		if !ok {
			return errs.New(errs.InvalidInput, "plugin_not_built", "本程序未包含配置中的插件").With("plugin", id)
		}
		manifests = append(manifests, pluginManifest)
	}
	if err := validateParameterSelection(values, enabled, parameters); err != nil {
		return err
	}
	if err := validateRemoteKeynodePrimary(parameters.keynodeClient, values.Node.ID); err != nil {
		return err
	}
	requiresWorkspace := false
	for _, id := range enabled {
		requiresWorkspace = requiresWorkspace || id == "files" || id == "exec"
	}
	if requiresWorkspace {
		if workspace == "" {
			return errs.New(errs.InvalidInput, "workspace_required", "启用文件或命令插件需要通过 --workspace 指定工作目录")
		}
		info, err := os.Stat(workspace)
		if err != nil {
			return errs.Wrap(err, errs.InvalidInput, "workspace_unavailable", "配置所需的工作目录不可访问")
		}
		if !info.IsDir() {
			return errs.New(errs.InvalidInput, "workspace_not_directory", "配置的工作目录必须是目录")
		}
	}
	if parameters.keynodeDirectory != nil && requiresWorkspace {
		inside, err := keynodeDirectoryWithinWorkspace(*parameters.keynodeDirectory, workspace)
		if err != nil {
			return errs.Wrap(err, errs.InvalidInput, "keynode_directory_unresolved", "密钥库目录的真实路径无法解析")
		}
		if inside {
			return errs.New(errs.InvalidInput, "keynode_directory_in_workspace", "密钥库目录不能位于 Agent 可访问的项目目录中")
		}
	}
	for role, provider := range values.Roles {
		if !slices.Contains(enabled, provider) {
			return errs.New(errs.InvalidInput, "role_provider_not_enabled", "角色提供者必须在当前启用的插件集合中").With("role", role).With("plugin", provider)
		}
		if _, ok := available[provider].Provides[role]; !ok {
			return errs.New(errs.InvalidInput, "role_not_provided", "所选插件没有提供该角色").With("role", role).With("plugin", provider)
		}
	}
	return registry.ValidateManifests(manifests, values.Roles)
}

// buildPlugins 只创建生效配置选择的模块；无显式列表时沿用命令行入口的选择。
func buildPlugins(ctx context.Context, values config.Values, home, node, workspace string, state *store.Store, demo bool, sessions *authz.Sessions, services ...agentApplicationServices) (modules []host.Module, retErr error) {
	parameters, err := parsePluginParameters(values.Plugin)
	if err != nil {
		return nil, err
	}
	enabled := selectedPluginIDs(values, workspace, demo)
	if err := validateParameterSelection(values, enabled, parameters); err != nil {
		return nil, err
	}
	if err := validateRemoteKeynodePrimary(parameters.keynodeClient, node); err != nil {
		return nil, err
	}
	defer func() {
		if retErr != nil {
			for i := len(modules) - 1; i >= 0; i-- {
				retErr = errors.Join(retErr, modules[i].Close(ctx))
			}
		}
	}()
	var agents *agentApplication
	if slices.Contains(enabled, "agent") {
		if len(services) != 1 {
			return nil, errs.New(errs.Precondition, "agent_services_missing", "Agent启动需要真实服务装配")
		}
		agents, err = newAgentApplication(home, node, workspace, parameters, state, sessions, services[0])
		if err != nil {
			return nil, err
		}
	}
	for _, id := range enabled {
		var module host.Module
		var err error
		switch id {
		case computeruse.ID:
			module, err = computeruse.New(computeruse.Config{AllowedApps: parameters.desktopApps, Authorize: authorizeDesktop})
		case cloud.ID:
			module = &cloud.Module{Config: *parameters.cloud, Caller: cloudCaller}
		case development.ID:
			module = &development.Module{Config: *parameters.development}
		case "files":
			module, err = files.New(workspace)
		case "exec":
			module, err = execplugin.New(workspace, filepath.Join(home, "plugins", "exec"))
		case "echo":
			module = &echo.Module{}
		case "collab":
			module = collab.NewWithSessionResolver(func(ctx context.Context, id string) (collab.SessionBinding, error) {
				if agents != nil && strings.HasPrefix(id, "thr_") {
					b, err := agents.agent.RunBinding(ctx, id)
					if err != nil {
						return collab.SessionBinding{}, err
					}
					original, err := agents.works.Get(ctx, ids.WorkID(b.Work))
					if err != nil {
						return collab.SessionBinding{}, err
					}
					return agentCollabSession(ctx, b, original)
				}
				session, err := sessions.Resolve(ctx, id)
				return collab.SessionBinding{Workspace: session.Workspace, Active: session.EndedAt == nil}, err
			})
		case "keynode":
			module, err = keynode.New(*parameters.keynodeDirectory)
		case "keynode-client":
			remote := *parameters.keynodeClient
			module, err = keynode.NewRemote(func(ctx context.Context, principal, ref string) ([]byte, error) {
				for _, route := range values.Peers {
					if route.Node == remote.primaryNode && route.ProxyOnly {
						return nil, errs.New(errs.Unavailable, "secret_direct_forbidden", "目标仅允许代理，独立取秘需要直连")
					}
				}
				if state == nil {
					return nil, errs.New(errs.Unavailable, "remote_secret_state_unavailable", "本机节点身份存储不可用")
				}
				card, key, err := selfPairing(ctx, state, home)
				if err != nil {
					return nil, errs.Wrap(err, errs.Unavailable, "remote_secret_identity_unavailable", "无法读取本机节点身份")
				}
				encryption, err := coreNodekey.LoadOrCreateEncryption(filepath.Join(home, "state", "node-encryption-key.pem"), true)
				if err != nil {
					return nil, errs.Wrap(err, errs.Unavailable, "remote_secret_encryption_key_unavailable", "无法准备本机秘密加密密钥")
				}
				client, err := peer.NewSecretClientSecure(card.Node, key, encryption, peer.NewTrust(state))
				if err != nil {
					return nil, errs.Wrap(err, errs.Unavailable, "remote_secret_client_unavailable", "无法准备本机秘密读取客户端")
				}
				return client.Get(ctx, remote.primaryNode, remote.address, principal, ref)
			})
		case "restic":
			module, err = restic.New(*parameters.restic, nil)
		case "agent":
			module = agents.agent
		case "agent-env":
			module = agents
		case "sandbox":
			if agents != nil {
				module = agents.sandboxModule
			} else {
				parent := filepath.Join(home, "run", "agent-supervisors")
				if err = os.MkdirAll(parent, 0700); err != nil {
					return modules, err
				}
				cfg := parameters.sandbox
				module = sandbox.NewLinuxModule(sandbox.LinuxSupervisorConfig{HelperPath: cfg.HelperPath, BubblewrapPath: cfg.BubblewrapPath, CgroupParent: cfg.CgroupParent, RuntimeParent: parent})
			}
		case "magpie":
			config := *parameters.magpie
			config.Node = node
			module, err = magpie.New(config)
		default:
			return modules, errs.New(errs.InvalidInput, "plugin_not_built", "本程序未包含配置中的插件").With("plugin", id)
		}
		if err != nil {
			return modules, err
		}
		modules = append(modules, module)
	}
	return modules, nil
}

// 桌面属于节点的图形会话。既有授权流水线先检查操作风险和节点范围。
func authorizeDesktop(ctx context.Context) error {
	p := authz.Identity(ctx)
	if p.ID == "" || !p.Access.Owner || p.AgentThread != "" || p.ViaNode != "" || p.SystemPlugin != "" {
		return errs.New(errs.PermissionDenied, "desktop_owner_required", "桌面访问需要节点用户的授权")
	}
	return nil
}
