package registry

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/manifest"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/obs"
)

type pluginHost struct {
	registry   *Registry
	manifest   manifest.Manifest
	operations []op.Def
	gates      []host.Gate
	roles      map[string]any
	sealed     bool
}

func (h *pluginHost) RegisterOp(def op.Def) error {
	if h.sealed {
		return errs.New(errs.Precondition, "provision_finished", "操作只能在 Provision 中登记")
	}
	declared := false
	for _, name := range h.manifest.Operations {
		if name == def.Name {
			declared = true
			break
		}
	}
	if !declared {
		return errs.New(errs.InvalidInput, "operation_not_declared", "操作没有在 Manifest 中声明")
	}
	for _, existing := range h.operations {
		if existing.Name == def.Name {
			return errs.New(errs.Conflict, "operation_exists", "操作重复登记")
		}
	}
	h.operations = append(h.operations, def)
	return nil
}

func (h *pluginHost) ProvideRole(name string, impl any) error {
	if h.sealed {
		return errs.New(errs.Precondition, "provision_finished", "角色只能在 Provision 中登记")
	}
	if _, ok := h.manifest.Provides[name]; !ok {
		return errs.New(errs.InvalidInput, "role_not_declared", "提供的角色没有在 Manifest 中声明")
	}
	if !implementsRole(name, impl) {
		return errs.New(errs.InvalidInput, "role_interface_mismatch", "提供者没有实现角色接口")
	}
	if _, exists := h.roles[name]; exists {
		return errs.New(errs.Conflict, "role_exists", "角色重复登记")
	}
	h.roles[name] = impl
	return nil
}

func (h *pluginHost) AddGate(g host.Gate) error {
	if h.sealed {
		return errs.New(errs.Precondition, "provision_finished", "检查器只能在 Provision 中登记")
	}
	if g == nil || g.Name() == "" {
		return errs.New(errs.InvalidInput, "invalid_gate", "检查器需要名称")
	}
	for _, existing := range h.gates {
		if existing.Name() == g.Name() {
			return errs.New(errs.Conflict, "gate_exists", "检查器重复登记")
		}
	}
	h.gates = append(h.gates, g)
	return nil
}

func (h *pluginHost) validatePrepared() error {
	if len(h.operations) != len(h.manifest.Operations) {
		return errs.New(errs.Precondition, "operation_declaration_mismatch", "实际登记操作与 Manifest 不一致")
	}
	if len(h.roles) != len(h.manifest.Provides) {
		return errs.New(errs.Precondition, "role_declaration_mismatch", "实际登记角色与 Manifest 不一致")
	}
	h.sealed = true
	return h.validateAgentOperations()
}

func (h *pluginHost) validateSubscriptions() error {
	for pattern, target := range h.manifest.Subscribes {
		if !event.ValidSubscriptionPattern(pattern) {
			return errs.New(errs.InvalidInput, "invalid_subscription_pattern", "订阅事件模式不在 Core 事件清单内").With("pattern", pattern)
		}
		var definition *op.Def
		for i := range h.operations {
			if h.operations[i].Name == target {
				definition = &h.operations[i]
				break
			}
		}
		if definition == nil {
			return errs.New(errs.InvalidInput, "subscription_target_missing", "订阅目标必须是本插件已登记的操作").With("operation", target)
		}
		if definition.Visibility != op.VisInternal {
			return errs.New(errs.InvalidInput, "subscription_target_not_internal", "订阅目标必须是 internal 操作").With("operation", target)
		}
		if definition.Idempotency != op.IdemKeyed {
			return errs.New(errs.InvalidInput, "subscription_target_not_keyed", "订阅目标必须声明 keyed 幂等").With("operation", target)
		}
		switch definition.Risk {
		case op.RiskRead, op.RiskWrite, op.RiskExec:
		default:
			return errs.New(errs.InvalidInput, "subscription_target_risk", "订阅目标不能是 external、destructive 或 admin 操作").With("operation", target)
		}
	}
	return nil
}

func (h *pluginHost) validateContributions() error {
	for point, targets := range h.manifest.Contributes {
		if !manifest.ValidContributionPoint(point) {
			return errs.New(errs.InvalidInput, "invalid_contribution_point", "贡献点不在 Core 清单内").With("point", point)
		}
		if len(targets) == 0 || len(targets) > 2 {
			return errs.New(errs.InvalidInput, "invalid_contribution_count", "每个贡献点必须声明一至两个操作").With("point", point)
		}
		for _, target := range targets {
			var definition *op.Def
			for i := range h.operations {
				if h.operations[i].Name == target {
					definition = &h.operations[i]
					break
				}
			}
			if definition == nil {
				return errs.New(errs.InvalidInput, "contribution_target_missing", "贡献点目标必须是本插件已登记的操作").With("operation", target)
			}
			if definition.Visibility != op.VisInternal {
				return errs.New(errs.InvalidInput, "contribution_target_not_internal", "贡献点目标必须是 internal 操作").With("operation", target)
			}
			if definition.Mode != op.ModeSync {
				return errs.New(errs.InvalidInput, "contribution_target_not_sync", "贡献点目标必须是同步操作").With("operation", target)
			}
			switch definition.Risk {
			case op.RiskRead, op.RiskWrite, op.RiskExec:
			default:
				return errs.New(errs.InvalidInput, "contribution_target_risk", "贡献点目标不能是 external、destructive 或 admin 操作").With("operation", target)
			}
		}
	}
	return nil
}

func (h *pluginHost) Call(ctx context.Context, req op.Request) op.Result {
	return h.registry.dispatch.Call(ctx, req)
}
func (h *pluginHost) Principal(ctx context.Context) (string, error) {
	id := authz.Identity(ctx).ID
	if id == "" {
		return "", errs.New(errs.PermissionDenied, "principal_required", "需要已验证身份")
	}
	return id, nil
}
func (h *pluginHost) Caller(ctx context.Context) (host.CallerInfo, error) {
	p := authz.Identity(ctx)
	if p.ID == "" {
		return host.CallerInfo{}, errs.New(errs.PermissionDenied, "principal_required", "需要已验证身份")
	}
	if p.ViaNode != "" && p.AgentThread != "" {
		return host.CallerInfo{}, errs.New(errs.PermissionDenied, "remote_agent_caller_unavailable", "跨节点尚未提供可信Agent调用来源")
	}
	return host.CallerInfo{Principal: p.ID, Client: p.Client, AgentThread: p.AgentThread}, nil
}
func (h *pluginHost) Store() host.Store    { return pluginStore{h} }
func (h *pluginHost) Events() host.Emitter { return h }
func (h *pluginHost) Resources() host.ResourceReader {
	if h.registry.options.Resources != nil {
		return h.registry.options.Resources
	}
	return unavailableServices{}
}
func (h *pluginHost) Secrets() host.SecretReader { return pluginSecrets{h} }
func (h *pluginHost) Lease(ctx context.Context, resource string, ttl time.Duration) (host.Lease, error) {
	manager := h.registry.options.Leases
	if manager == nil {
		return nil, errs.New(errs.Unavailable, "lease_not_integrated", "插件租约尚未接入")
	}
	principal := authz.Identity(ctx)
	if principal.ID == "" {
		return nil, errs.New(errs.PermissionDenied, "principal_required", "租约需要已验证身份")
	}
	meta := obs.Context(ctx)
	holderKind, holder, err := h.leaseHolder(ctx, principal, meta)
	if err != nil {
		return nil, err
	}
	if holder == "" {
		return nil, errs.New(errs.Precondition, "lease_context_required", "租约需要绑定当前任务或会话")
	}
	// Host.Lease 不暴露共享租约开关；插件取得的资源权利默认独占，
	// 需要共享时由后续显式操作声明其策略。
	return manager.LeaseWithAuthority(ctx, resource, holderKind, holder, ttl, true, principal.ID, string(meta.Parent))
}

func (h *pluginHost) leaseHolder(ctx context.Context, principal authz.Principal, meta obs.Meta) (string, string, error) {
	if principal.AgentThread != "" {
		return "thread", principal.AgentThread, nil
	}
	if meta.Agent != "" {
		return "thread", meta.Agent, nil
	}
	if meta.Session != "" {
		return "session", meta.Session, nil
	}
	if meta.Op != "" {
		var workID sql.NullString
		err := h.registry.state.DB().QueryRowContext(ctx, `SELECT work FROM op_log WHERE id=?`, meta.Op).Scan(&workID)
		switch {
		case err == nil && workID.Valid && workID.String != "":
			return "work", workID.String, nil
		case errors.Is(err, sql.ErrNoRows):
			return "session", string(meta.Op), nil
		case err != nil:
			return "", "", errs.Wrap(err, errs.Unavailable, "lease_holder_unavailable", "无法读取当前操作的任务归属")
		default:
			return "session", string(meta.Op), nil
		}
	}
	if principal.Client != "" {
		return "session", principal.Client, nil
	}
	return "session", principal.ID, nil
}

func (h *pluginHost) Config(target any) error {
	data, ok := h.registry.options.Config[h.manifest.ID]
	if !ok {
		return errs.New(errs.Precondition, "plugin_config_missing", "插件配置尚未提供")
	}
	if err := json.Unmarshal(data, target); err != nil {
		return errs.Wrap(err, errs.InvalidInput, "invalid_plugin_config", "插件配置类型无效")
	}
	return nil
}

func (h *pluginHost) Emit(ctx context.Context, e event.Event) error { return h.emit(ctx, ctx, e) }
func (h *pluginHost) emit(ctx, txctx context.Context, e event.Event) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	allowed := false
	for _, name := range h.manifest.Events {
		if e.Type == name {
			allowed = true
			break
		}
	}
	if !allowed {
		return errs.New(errs.PermissionDenied, "event_not_declared", "事件没有在 Manifest 中声明")
	}
	if e.Op == "" {
		e.Op = obs.Context(ctx).Op
	}
	return h.registry.state.Emit(txctx, e)
}

// pluginStore 的 SQL 句柄仅供可信 builtin 使用；前缀规则由依赖测试约束。
type pluginStore struct{ h *pluginHost }

func (s pluginStore) DB() *sql.DB { return s.h.registry.state.DB() }
func (s pluginStore) Tx(ctx context.Context, fn func(host.Tx) error) error {
	return s.h.registry.state.WithTx(ctx, func(txctx context.Context, tx *sql.Tx) error { return fn(pluginTx{tx: tx, h: s.h, ctx: txctx}) })
}

type pluginTx struct {
	tx  *sql.Tx
	h   *pluginHost
	ctx context.Context
}

func (t pluginTx) Emit(ctx context.Context, e event.Event) error { return t.h.emit(ctx, t.ctx, e) }

func (t pluginTx) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return t.tx.ExecContext(ctx, query, args...)
}
func (t pluginTx) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return t.tx.QueryContext(ctx, query, args...)
}
func (t pluginTx) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return t.tx.QueryRowContext(ctx, query, args...)
}

type unavailableServices struct{}

func (unavailableServices) Get(context.Context, host.ResourceRef) (host.Resource, error) {
	return host.Resource{}, errs.New(errs.Unavailable, "resources_not_integrated", "资源读取能力尚未接入")
}

var _ host.Host = (*pluginHost)(nil)
var _ host.Store = pluginStore{}
var _ host.Tx = pluginTx{}
