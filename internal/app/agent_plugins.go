package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/manifest"
	"github.com/wqfc09/unimi/core/contract/op"
	replicaRole "github.com/wqfc09/unimi/core/contract/roles/replica"
	runtimerole "github.com/wqfc09/unimi/core/contract/roles/runtime"
	snapshotrole "github.com/wqfc09/unimi/core/contract/roles/snapshot"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/store"
	"github.com/wqfc09/unimi/core/core/work"
	"github.com/wqfc09/unimi/plugins/agent"
	"github.com/wqfc09/unimi/plugins/collaboration-collab"
	"github.com/wqfc09/unimi/plugins/filesystem-files"
	agentenv "github.com/wqfc09/unimi/plugins/runtime-agent-env"
	"github.com/wqfc09/unimi/plugins/sandbox"
)

type agentApplicationServices struct {
	tokens     *authz.Tokens
	works      *work.Manager
	mcpAddress func() string
}

// agentApplication 只在装配层连接具体插件；各插件继续只导入公开 contract。
type agentApplication struct {
	*agentenv.Module
	agent          *agent.Module
	sandboxModule  *sandbox.LinuxModule
	backend        *sandbox.LinuxBackend
	execution      *agentExecution
	checkout       *files.CheckoutManager
	executionCfg   agentExecutionConfig
	works          *work.Manager
	home, source   string
	info           runtimerole.Info
	preflightError error
}

func newAgentApplication(home, node, source string, parameters pluginParameters, state *store.Store, sessions *authz.Sessions, services agentApplicationServices) (*agentApplication, error) {
	if runtime.GOOS != "linux" {
		return nil, errs.New(errs.Precondition, "linux_agent_execution_required", "Agent 正式执行当前需要已委派 cgroup 的 Linux 节点")
	}
	if services.tokens == nil || services.works == nil || services.mcpAddress == nil {
		return nil, errs.New(errs.Precondition, "agent_services_missing", "Agent 装配需要真实任务、认证和 MCP 服务")
	}
	packageRoot, err := agentPackageRoot(parameters.agentEnv.PackageRoot, source)
	if err != nil {
		return nil, err
	}
	architecture := map[string]string{"amd64": "x64", "arm64": "arm64"}[runtime.GOARCH]
	if architecture == "" {
		return nil, errs.New(errs.Precondition, "agent_architecture_unsupported", "环境包只支持 Linux amd64 或 arm64")
	}
	nodeBin := filepath.Join(packageRoot, ".tools", "t3-runtime", "node-v26.12.1-linux-"+architecture, "bin")
	// 旧安装包使用 runtimes。整套选择，避免混用不同包里的桥和 Pi。
	runtimeRoot := filepath.Join(packageRoot, "plugins", "runtime-impl")
	if _, err := os.Lstat(runtimeRoot); os.IsNotExist(err) {
		runtimeRoot = filepath.Join(packageRoot, "plugins", "runtimes")
	} else if err != nil {
		return nil, errs.Wrap(err, errs.Precondition, "agent_package_unavailable", "无法检查固定运行环境目录")
	}
	bridge := filepath.Join(runtimeRoot, "t3-bridge")
	piModules := filepath.Join(runtimeRoot, "t3-probe", "node_modules")
	data, err := os.ReadFile(filepath.Join(piModules, "@earendil-works", "pi-coding-agent", "package.json"))
	var pi struct {
		Version string `json:"version"`
	}
	if err != nil || json.Unmarshal(data, &pi) != nil || pi.Version != "1.4.0" {
		return nil, errs.New(errs.Precondition, "pi_package_version_mismatch", "环境包必须包含固定 Pi 1.4.0")
	}
	parent := filepath.Join(home, "run", "agent-supervisors")
	for _, directory := range []string{parent, filepath.Join(home, "checkouts")} {
		if err := os.MkdirAll(directory, 0700); err != nil {
			return nil, err
		}
	}
	supervisor := sandbox.LinuxSupervisorConfig{HelperPath: parameters.sandbox.HelperPath, BubblewrapPath: parameters.sandbox.BubblewrapPath, CgroupParent: parameters.sandbox.CgroupParent, RuntimeParent: parent}
	a := &agentApplication{home: home, source: source, works: services.works, backend: sandbox.NewLinuxBackend(supervisor), sandboxModule: sandbox.NewLinuxModule(supervisor)}
	a.executionCfg = agentExecutionConfig{Node: node, Instance: "rti_pi", NodeBinary: filepath.Join(nodeBin, "node"), Entry: filepath.Join(bridge, "entry.mjs"), Path: strings.Join([]string{filepath.Join(piModules, ".bin"), nodeBin, "/usr/bin", "/bin"}, string(os.PathListSeparator)), ReadOnly: []string{nodeBin, bridge, piModules, "/usr/lib", "/usr/bin"}, Limits: parameters.sandbox.Limits}
	a.agent = agent.New(agent.Config{
		Instances:    []agent.InstanceConfig{{ID: "rti_pi", Driver: "pi", Node: node, Label: "Pi via T3", Provider: "agent-env", Enabled: true}},
		ComputeNodes: []string{node},
		StorageNodes: []string{node},
		SessionResolver: func(ctx context.Context, id string) (agent.SessionBinding, error) {
			session, err := sessions.Resolve(ctx, id)
			return agent.SessionBinding{ID: session.ID, Principal: session.Principal, Client: session.Client, Workspace: session.Workspace, EndedAt: session.EndedAt}, err
		},
		InspectInstance: func(ctx context.Context, _ string) (runtimerole.Info, runtimerole.Status, error) {
			if a.preflightError != nil {
				return a.info, runtimerole.Status{Reason: errs.Normalize(a.preflightError).Reason}, nil
			}
			status, err := a.backend.Probe(ctx)
			return a.info, runtimerole.Status{Ready: status.Ready, Reason: status.Reason}, err
		},
		PrepareThread: func(ctx context.Context, binding *agent.ThreadPreparation, w host.WorkHandle) (runtimerole.Runtime, runtimerole.ThreadSpec, error) {
			return a.execution.PrepareThread(ctx, binding, w)
		},
		ReplicaRecovery: func(ctx context.Context, binding agent.CompletionBinding) error {
			return a.execution.RecoverReplica(ctx, binding)
		},
		ReplicaPreparer: func(ctx context.Context, b *agent.ThreadPreparation, w host.WorkHandle) error {
			if a.checkout == nil {
				return errs.New(errs.Unavailable, "replica_provider_unavailable", "跨节点 Replica 准备需要已装配的取件提供者")
			}
			_, _, err := a.checkout.PrepareReplicaOnStorage(ctx, files.ReplicaPreparationRequest{
				Workspace: b.Workspace, Snapshot: b.Snapshot, Revision: b.Revision,
				SourceNode: b.SourceNode, TargetNode: b.TargetNode, Owner: b.Thread, CheckoutID: b.Checkout,
			}, w)
			return err
		},
		ReplicaRecoveryBinding: func(ctx context.Context, startWork, workspace, owner string) (agent.ReplicaBinding, error) {
			if a.checkout == nil {
				return agent.ReplicaBinding{}, errs.New(errs.Unavailable, "replica_binding_unavailable", "Replica provider 尚未完成装配")
			}
			binding, err := a.checkout.ReplicaBindingForWork(ctx, startWork, workspace, owner)
			return agent.ReplicaBinding{ID: binding.ReplicaID, Baseline: binding.BaselineID, Owner: binding.Owner, Lease: binding.LeaseID, State: binding.State}, err
		},
		RuntimeForThread: func(ctx context.Context, binding agent.CompletionBinding) (runtimerole.Runtime, error) {
			return a.execution.RuntimeForThread(ctx, binding)
		},
		CompletionCleanup: func(ctx context.Context, binding agent.CompletionBinding, w host.WorkHandle) error {
			return a.execution.CompletionCleanup(ctx, binding, w)
		},
	})
	issue, revoke := agentMCPCallbacks(state, services.tokens, a.agent, sessions, node, services.mcpAddress)
	a.Module, err = agentenv.New(agentenv.Config{EnvVersion: parameters.agentEnv.Version, DefaultRoute: parameters.agentEnv.DefaultRoute, Protocol: "openai.responses", RunRoot: filepath.Join(home, "run", "agent-env"), SessionRoot: filepath.Join(home, "agent-homes"), IssueMCP: issue, RevokeMCP: revoke})
	return a, err
}

func (a *agentApplication) Manifest() manifest.Manifest {
	result := a.Module.Manifest()
	result.Requires[snapshotrole.Role] = snapshotrole.Version
	if result.Provides == nil {
		result.Provides = map[string]manifest.Provision{}
	}
	result.Provides[replicaRole.Role] = manifest.Provision{Version: replicaRole.Version, Multi: true}
	return result
}

func (a *agentApplication) Capabilities() []host.Capability {
	capabilities := a.Module.Capabilities()
	if a.checkout != nil {
		return append(capabilities, a.checkout.Capabilities()...)
	}
	return append(capabilities, host.Capability{Name: replicaRole.Role + "@" + replicaRole.Version, Ready: false, Reason: "Replica provider 尚未完成可信装配"})
}

func (a *agentApplication) Provision(ctx context.Context, h host.Host) error {
	if err := a.Module.Provision(ctx, h); err != nil {
		return err
	}
	provider, err := h.Role(snapshotrole.Role)
	if err != nil {
		return err
	}
	snapshots, ok := provider.(snapshotrole.Store)
	if !ok {
		return errs.New(errs.Precondition, "snapshot_store_invalid", "私有副本需要真实快照提供者")
	}
	checkout, err := files.NewCheckoutManager(ctx, h.Store(), snapshots, h.Resources(), files.CheckoutConfig{Root: filepath.Join(a.home, "checkouts"), SourceRoots: []string{a.source}, Node: a.executionCfg.Node, Requester: checkoutCaller})
	if err != nil {
		return err
	}
	a.checkout = checkout
	a.agent.SetReplicaResolver(func(ctx context.Context, b agent.ThreadPreparation) (agent.ReplicaBinding, error) {
		binding, err := checkout.ReplicaBindingForCheckout(ctx, b.Checkout)
		if err != nil {
			return agent.ReplicaBinding{}, err
		}
		if binding.ReplicaID == "" {
			return agent.ReplicaBinding{}, nil
		}
		if binding.Owner != b.Thread {
			return agent.ReplicaBinding{}, errs.New(errs.PermissionDenied, "agent_replica_owner_required", "线程不能绑定其他 owner 的 Replica")
		}
		return agent.ReplicaBinding{ID: binding.ReplicaID, Baseline: binding.BaselineID, Owner: binding.Owner, Lease: binding.LeaseID}, nil
	})
	// agentApplication has its own pluginHost (a.Module is agent-env); this is
	// intentionally a second Multi provider alongside the standalone files
	// module's slot, not a duplicate registration in one Host.
	if err := checkout.ProvideRole(h); err != nil {
		return err
	}
	a.execution, err = newAgentExecution(a.executionCfg, checkout, a.Module, a.backend, a.works)
	if err != nil {
		return err
	}
	a.info, a.preflightError = a.execution.probePackage(ctx, filepath.Join(a.home, "run"))
	return a.preflightError
}

// CheckoutDefinitions 返回可信私有取件入口，供 Core 组装层发布。
func (a *agentApplication) CheckoutDefinitions() []op.Def {
	if a.checkout == nil {
		return nil
	}
	return a.checkout.Definitions()
}

func (a *agentApplication) Close(ctx context.Context) error {
	var err error
	if a.execution != nil {
		err = a.execution.Close(ctx)
	}
	return errors.Join(err, a.Module.Close(ctx))
}

// agentPackageRoot 防止只读环境包与用户源目录互相包含。
func agentPackageRoot(configured, source string) (string, error) {
	root, err := filepath.EvalSymlinks(configured)
	if err != nil {
		return "", errs.Wrap(err, errs.Precondition, "agent_package_unavailable", "无法读取固定环境包")
	}
	for _, pair := range [][2]string{{root, source}, {source, root}} {
		inside, err := keynodeDirectoryWithinWorkspace(pair[0], pair[1])
		if err != nil || inside {
			return "", errs.Wrap(err, errs.Precondition, "agent_package_in_workspace", "固定运行时环境包必须与用户源码目录双向独立")
		}
	}
	return root, nil
}

func agentCollabSession(ctx context.Context, b agent.RunBinding, original host.WorkRecord) (collab.SessionBinding, error) {
	caller := authz.Identity(ctx)
	if original.Principal == "" || original.Principal != caller.ID || original.Workspace != b.Workspace || (caller.AgentThread != "" && caller.AgentThread != b.ID && caller.AgentThread != b.CreatorRef) {
		return collab.SessionBinding{}, errs.New(errs.PermissionDenied, "agent_session_owner_required", "只能访问本人创建、自己管理的Agent会话")
	}
	return collab.SessionBinding{Workspace: b.Workspace, Active: b.State != "ended" && b.State != "packed" && b.State != "broken"}, nil
}
