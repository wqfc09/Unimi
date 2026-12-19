// Package agent 保存运行时编排事实；沙箱执行仍由专属宿主组件负责。
package agent

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/manifest"
	"github.com/wqfc09/unimi/core/contract/roles/runtime"
	"github.com/wqfc09/unimi/core/contract/slots"
)

//go:embed migrations/*.sql
var migrations embed.FS

// InstanceConfig 来自可信宿主装配，Provider 固定到角色提供者，禁止自动换账号。
type InstanceConfig struct {
	ID, Driver, Node, Label, Provider string
	Enabled                           bool
}
type Config struct {
	Instances []InstanceConfig
	// ComputeNodes is a trusted host declaration. Runtime Instance nodes are
	// not implicitly Compute providers.
	ComputeNodes []string
	// StorageNodes is a trusted host declaration. Runtime Instance nodes are
	// not implicitly Storage providers.
	StorageNodes    []string
	SessionResolver SessionResolver
	ReplicaResolver ReplicaResolver
	// ReplicaPreparer materializes a remote Snapshot into the selected Storage
	// node before the runtime is started. It is trusted host plumbing and is
	// only invoked when the preparation reference names distinct source/target
	// nodes.
	ReplicaPreparer func(context.Context, *ThreadPreparation, host.WorkHandle) error
	// ReplicaRecoveryBinding finds a provider-issued Replica by the original
	// Start Work when startup crashed before p_agent_thread could persist the
	// binding. It is trusted host plumbing; an empty binding means no durable
	// materialization was found.
	ReplicaRecoveryBinding func(context.Context, string, string, string) (ReplicaBinding, error)
	// ReplicaRecovery is a trusted, idempotent finalizer for a persisted
	// materialization whose thread never obtained a runtime reference.
	ReplicaRecovery   func(context.Context, CompletionBinding) error
	CompletionCleanup CompletionCleanup
	PrepareThread     PrepareThread
	RuntimeForThread  func(context.Context, CompletionBinding) (runtime.Runtime, error)
	InspectInstance   func(context.Context, string) (runtime.Info, runtime.Status, error)
	ComputeSelector   ComputeSelector
}

// ComputeSelectionInput is the trusted boundary for selecting the Compute
// slot. The caller cannot add a Node to the candidate set through this input.
type ComputeSelectionInput struct {
	Mode            slots.ComputeMode `json:"mode" enum:"auto,explicit,agent"`
	RequestedNode   string            `json:"requested_node,omitempty"`
	InstanceNode    string            `json:"instance_node"`
	StorageNode     string            `json:"storage_node"`
	CandidateNodes  []string          `json:"candidate_nodes"`
	AuthorizedNodes []string          `json:"authorized_nodes"`
	RuntimeReady    bool              `json:"runtime_ready"`
	SandboxReady    bool              `json:"sandbox_ready"`
}

// ComputeSelectionResult is returned by a trusted selector and persisted as
// the selection record on the thread.
type ComputeSelectionResult struct {
	Node   string
	Record slots.SelectionRecord
}

// ComputeSelector is host-provided policy. The built-in selector keeps the
// legacy local path working and rejects cross-Node execution as unavailable.
type ComputeSelector func(context.Context, ComputeSelectionInput) (ComputeSelectionResult, error)

// Module 将公开操作与持久状态机放在同一串行边界内。
type Module struct {
	mu        sync.Mutex
	config    Config
	h         host.Host
	store     host.Store
	ctx       context.Context
	cancel    context.CancelFunc
	watches   map[string]context.CancelFunc
	watchErr  map[string]error
	wg        sync.WaitGroup
	completed map[string]chan struct{}
	// delta 只用于宿主内部的临时转发；Host.Emitter 是持久 outbox，不能用来发送片段。
	delta func(runtime.Event)
}

func New(config Config) *Module { return &Module{config: config} }

// SetReplicaResolver installs the trusted Core/files binding resolver after
// provider provisioning. It never accepts an Agent-supplied owner or path.
func (m *Module) SetReplicaResolver(resolve ReplicaResolver) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.config.ReplicaResolver = resolve
}
func (*Module) Manifest() manifest.Manifest {
	return manifest.Manifest{ID: "agent", Version: "0.1.0", Contract: manifest.ContractMajor, Kind: manifest.Builtin,
		Category: manifest.CategoryRuntime, Tier: manifest.TierL3,
		Optional:   map[string]string{runtime.Role: runtime.Version, "sandbox.backend": "1", "agent.env": "1"},
		Operations: []string{"agent.instance.list", "agent.instance.probe", "agent.identity.register", "agent.thread.start", "agent.thread.get", "agent.thread.list", "agent.item.list", "agent.thread.complete", "agent.turn.start", "agent.turn.steer", "agent.turn.interrupt", "agent.request.respond"},
		Events:     []string{"agent.thread.changed", "agent.thread.completed", "agent.turn.changed", "agent.item.added", "agent.request.opened", "agent.request.resolved"}}
}
func (m *Module) Provision(ctx context.Context, h host.Host) error {
	m.h = h
	m.store = h.Store()
	if err := migrate(ctx, m.store); err != nil {
		return err
	}
	m.ctx, m.cancel = context.WithCancel(context.Background())
	m.watches = make(map[string]context.CancelFunc)
	m.watchErr = make(map[string]error)
	m.completed = make(map[string]chan struct{})
	for _, cfg := range m.config.Instances {
		if cfg.ID == "" || cfg.Node == "" || cfg.Provider == "" {
			return errs.New(errs.InvalidInput, "instance_config_invalid", "运行时实例需要 ID、节点与固定提供者")
		}
		if cfg.Driver != "pi" && cfg.Driver != "claude" && cfg.Driver != "codex" && cfg.Driver != "opencode" {
			return errs.New(errs.InvalidInput, "driver_invalid", "未知的运行时驱动")
		}
		if _, err := m.store.DB().ExecContext(ctx, `INSERT INTO p_agent_runtime_instance(id,driver,node,label,enabled) VALUES(?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET label=excluded.label,enabled=excluded.enabled WHERE driver=excluded.driver AND node=excluded.node`, cfg.ID, cfg.Driver, cfg.Node, cfg.Label, cfg.Enabled); err != nil {
			return storage(err)
		}
	}
	for _, def := range m.Definitions() {
		if err := h.RegisterOp(def); err != nil {
			return err
		}
	}
	return nil
}
func migrate(ctx context.Context, s host.Store) error {
	return s.Tx(ctx, func(tx host.Tx) error {
		if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS p_agent_schema_version(version INTEGER PRIMARY KEY) STRICT`); err != nil {
			return storage(err)
		}
		var version int
		if err := tx.QueryRowContext(ctx, `SELECT coalesce(max(version),0) FROM p_agent_schema_version`).Scan(&version); err != nil {
			return storage(err)
		}
		if version > 7 {
			return errs.New(errs.Precondition, "agent_schema_too_new", "Agent 数据版本高于当前插件")
		}
		for i, name := range []string{"0001_lifecycle.sql", "0002_runtime_references.sql", "0003_creator_binding.sql", "0004_completion.sql", "0005_replica_binding.sql", "0006_thread_slots.sql", "0007_replica_recovery.sql"} {
			if version >= i+1 {
				continue
			}
			data, err := migrations.ReadFile("migrations/" + name)
			if err != nil {
				return storage(err)
			}
			if _, err = tx.ExecContext(ctx, string(data)); err != nil {
				return storage(err)
			}
			if _, err = tx.ExecContext(ctx, `INSERT INTO p_agent_schema_version(version) VALUES(?)`, i+1); err != nil {
				return storage(err)
			}
		}
		return nil
	})
}

// SetDeltaForwarder 安装可信宿主内的临时转发器；回调应快速返回。
func (m *Module) SetDeltaForwarder(forward func(runtime.Event)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.delta = forward
}

func (m *Module) Close(ctx context.Context) error {
	if m.cancel != nil {
		m.cancel()
	}
	done := make(chan struct{})
	go func() { m.wg.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (m *Module) Capabilities() []host.Capability {
	execution := host.Capability{Name: "agent.execution", Reason: "sandbox_worker_binding_unavailable"}
	if m.store != nil && m.config.PrepareThread != nil && m.config.RuntimeForThread != nil && m.config.CompletionCleanup != nil && m.config.InspectInstance != nil {
		for _, instance := range m.config.Instances {
			if !instance.Enabled {
				continue
			}
			info, status, err := m.config.InspectInstance(context.Background(), instance.ID)
			if err != nil {
				execution.Reason = errs.Normalize(err).Reason
				continue
			}
			execution.Reason = status.Reason
			if status.Ready && info.Name != "" && len(info.Caps.Approvals.NativeModes) > 0 {
				execution.Ready = true
				execution.Reason = ""
				break
			}
		}
	}
	return []host.Capability{{Name: "agent.lifecycle", Ready: m.store != nil}, execution}
}
func storage(err error) error {
	return errs.Wrap(err, errs.Internal, "agent_storage_failed", "Agent 持久记录操作失败")
}
func encode(v any) string { b, _ := json.Marshal(v); return string(b) }
func (m *Module) runtime(ctx context.Context, instance string) (runtime.Runtime, error) {
	provider, err := m.configuredProvider(ctx, instance)
	if err != nil {
		return nil, err
	}
	refs, err := m.h.Roles(runtime.Role)
	if err != nil {
		return nil, err
	}
	for _, ref := range refs {
		if ref.Provider == provider {
			r, ok := ref.Impl.(runtime.Runtime)
			if !ok || r == nil {
				return nil, errs.New(errs.Precondition, "runtime_contract_invalid", "提供者未实现运行时契约")
			}
			return r, nil
		}
	}
	return nil, errs.New(errs.Unavailable, "runtime_provider_unavailable", fmt.Sprintf("运行时提供者 %s 当前不可用", provider))
}
func (m *Module) configuredProvider(ctx context.Context, instance string) (string, error) {
	var enabled bool
	var provider string
	for _, cfg := range m.config.Instances {
		if cfg.ID == instance {
			provider = cfg.Provider
			break
		}
	}
	if provider == "" {
		return "", errs.New(errs.Unavailable, "instance_config_missing", "实例缺少可信宿主配置")
	}
	if err := m.store.DB().QueryRowContext(ctx, `SELECT enabled FROM p_agent_runtime_instance WHERE id=?`, instance).Scan(&enabled); err != nil {
		return "", recordError(err, "instance")
	}
	if !enabled {
		return "", errs.New(errs.Precondition, "instance_disabled", "运行时实例已关闭")
	}
	return provider, nil
}

func (m *Module) inspectInstance(ctx context.Context, instance string) (runtime.Info, runtime.Status, error) {
	if m.config.InspectInstance != nil {
		if _, err := m.configuredProvider(ctx, instance); err != nil {
			return runtime.Info{}, runtime.Status{}, err
		}
		return m.config.InspectInstance(ctx, instance)
	}
	r, err := m.runtime(ctx, instance)
	if err != nil {
		return runtime.Info{}, runtime.Status{}, err
	}
	status, err := r.Probe(ctx)
	return r.Info(), status, err
}

var _ host.Module = (*Module)(nil)
var _ host.Reconciler = (*Module)(nil)
