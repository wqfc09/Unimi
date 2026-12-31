// Package registry 校验插件声明，按角色依赖准备并原子发布操作与角色。
package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/manifest"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/dispatch"
	"github.com/wqfc09/unimi/core/core/store"
	"github.com/wqfc09/unimi/core/core/work"
)

// Options 是运行入口已解析的本机配置；配置 schema 校验属于 config 模块。
type Options struct {
	RoleProviders map[string]string
	Config        map[string]json.RawMessage
	Resources     host.ResourceReader
	// Leases 把 Core 的资源权利原语提供给内置插件。
	Leases *work.Manager
}

type loaded struct {
	module       host.Module
	host         *pluginHost
	capabilities []host.Capability
}

// Registry 只加载可信内置模块；外部进程传输尚未接入。
type Registry struct {
	state     *store.Store
	dispatch  *dispatch.Dispatcher
	options   Options
	lifecycle sync.Mutex
	mu        sync.RWMutex
	loaded    map[string]*loaded
	order     []string
}

// New 创建插件注册器；相同运行入口只创建一个实例。
func New(state *store.Store, dispatcher *dispatch.Dispatcher, options Options) *Registry {
	return &Registry{state: state, dispatch: dispatcher, options: options, loaded: map[string]*loaded{}}
}

// Load 按依赖顺序加载，失败只阻断相关模块；无关模块继续准备。
func (r *Registry) Load(ctx context.Context, modules ...host.Module) error {
	r.lifecycle.Lock()
	defer r.lifecycle.Unlock()
	candidates := map[string]host.Module{}
	manifests := map[string]manifest.Manifest{}
	failures := map[string]error{}
	var problems []error
	for _, module := range modules {
		if module == nil {
			problems = append(problems, errs.New(errs.InvalidInput, "nil_module", "插件不能为空"))
			continue
		}
		m := module.Manifest()
		if err := validateManifest(m); err != nil {
			problems = append(problems, fmt.Errorf("plugin %s: %w", m.ID, err))
			continue
		}
		m.SecretRefs = append([]string(nil), m.SecretRefs...)
		if m.Agent != nil {
			m.Operations = slices.Clone(m.Operations)
			agent := cloneAgent(*m.Agent)
			m.Agent = &agent
		}
		if _, exists := manifests[m.ID]; exists {
			failures[m.ID] = errs.New(errs.Conflict, "plugin_exists", "插件 ID 重复")
			continue
		}
		r.mu.RLock()
		_, exists := r.loaded[m.ID]
		r.mu.RUnlock()
		if exists {
			problems = append(problems, errs.New(errs.Conflict, "plugin_exists", "插件已加载").With("plugin", m.ID))
			continue
		}
		candidates[m.ID], manifests[m.ID] = module, m
	}
	order, graphErrors := r.plan(manifests)
	for id, err := range graphErrors {
		failures[id] = err
	}
	for _, id := range sortedKeys(manifests) {
		m := manifests[id]
		if err := r.saveState(ctx, m, "discovered", ""); err != nil {
			failures[id] = err
		}
	}
	for _, id := range order {
		m := manifests[id]
		if failures[id] != nil {
			continue
		}
		if err := r.checkRequired(m); err != nil {
			failures[id] = err
			continue
		}
		if err := r.saveState(ctx, m, "provisioning", ""); err != nil {
			failures[id] = err
			continue
		}
		h := &pluginHost{registry: r, manifest: m, roles: map[string]any{}}
		if err := candidates[id].Provision(ctx, h); err != nil {
			failures[id] = errors.Join(err, closeModule(ctx, candidates[id]))
			continue
		}
		if err := h.validatePrepared(); err != nil {
			failures[id] = errors.Join(err, closeModule(ctx, candidates[id]))
			continue
		}
		if err := h.validateSubscriptions(); err != nil {
			failures[id] = errors.Join(err, closeModule(ctx, candidates[id]))
			continue
		}
		if err := h.validateContributions(); err != nil {
			failures[id] = errors.Join(err, closeModule(ctx, candidates[id]))
			continue
		}
		for _, def := range h.operations {
			if def.Mode == op.ModeWork {
				if _, ok := candidates[id].(host.Reconciler); !ok {
					failures[id] = errs.New(errs.Precondition, "work_reconciler_required", "提供长任务的插件必须实现对账接口")
				}
				break
			}
		}
		if failures[id] != nil {
			failures[id] = errors.Join(failures[id], closeModule(ctx, candidates[id]))
			continue
		}
		caps := append([]host.Capability(nil), candidates[id].Capabilities()...)
		for role, version := range m.Optional {
			if err := r.dependencyReady(role, version); err != nil {
				caps = append(caps, host.Capability{Name: "optional:" + role, Ready: false, Reason: errs.Normalize(err).Reason})
			}
		}
		state := "ready"
		for _, cap := range caps {
			if cap.Name == "" || (!cap.Ready && cap.Reason == "") {
				failures[id] = errs.New(errs.InvalidInput, "invalid_capability", "能力需要名称，未就绪能力需要原因")
				break
			}
			if !cap.Ready {
				state = "degraded"
			}
		}
		if failures[id] != nil {
			failures[id] = errors.Join(failures[id], closeModule(ctx, candidates[id]))
			continue
		}
		if err := r.savePrepared(ctx, m, state, caps); err != nil {
			failures[id] = errors.Join(err, closeModule(ctx, candidates[id]))
			continue
		}
		// Host.Role 与发布共享同一把锁，已发布操作看到的角色集合保持完整。
		r.mu.Lock()
		err := r.dispatch.Publish(id, h.operations, h.gates)
		if err == nil {
			r.loaded[id] = &loaded{candidates[id], h, caps}
			r.order = append(r.order, id)
		}
		r.mu.Unlock()
		if err != nil {
			failures[id] = errors.Join(err, closeModule(ctx, candidates[id]))
		}
	}
	for _, id := range sortedKeys(failures) {
		err := failures[id]
		reason := "plugin_load_failed"
		var standard *errs.Error
		if errors.As(err, &standard) {
			reason = standard.Reason
		}
		if saveErr := r.saveState(ctx, manifests[id], "failed", reason); saveErr != nil {
			err = errors.Join(err, saveErr)
		}
		if _, saveErr := r.state.DB().ExecContext(ctx, `UPDATE capability SET ready=0,reason=?,checked_at=? WHERE plugin=?`, reason, time.Now().UTC().UnixMilli(), id); saveErr != nil {
			err = errors.Join(err, saveErr)
		}
		problems = append(problems, fmt.Errorf("plugin %s: %w", id, err))
	}
	return errors.Join(problems...)
}

// Capabilities 返回当前已发布模块的能力快照。
func (r *Registry) Capabilities() map[string][]host.Capability {
	r.mu.RLock()
	defer r.mu.RUnlock()
	result := map[string][]host.Capability{}
	for id, item := range r.loaded {
		result[id] = append([]host.Capability(nil), item.capabilities...)
	}
	return result
}

// RefreshCapabilities re-reads a loaded module after trusted assembly binds a
// late provider slot. It keeps plugin.list and the persisted capability table
// aligned with the provider that is actually ready to serve.
func (r *Registry) RefreshCapabilities(ctx context.Context, id string) error {
	r.mu.RLock()
	item := r.loaded[id]
	r.mu.RUnlock()
	if item == nil {
		return errs.New(errs.NotFound, "plugin_not_loaded", "插件尚未加载")
	}
	caps := append([]host.Capability(nil), item.module.Capabilities()...)
	for _, cap := range caps {
		if cap.Name == "" || (!cap.Ready && cap.Reason == "") {
			return errs.New(errs.InvalidInput, "invalid_capability", "能力需要名称，未就绪能力需要原因")
		}
	}
	var state string
	if err := r.state.DB().QueryRowContext(ctx, `SELECT state FROM plugin WHERE id=?`, id).Scan(&state); err != nil {
		return err
	}
	if err := r.savePrepared(ctx, item.host.manifest, state, caps); err != nil {
		return err
	}
	r.mu.Lock()
	if current := r.loaded[id]; current != nil {
		current.capabilities = caps
	}
	r.mu.Unlock()
	return nil
}

// Close 逆序关闭；每个模块最多等待三十秒。调用前运行入口须停止接收操作。
// 活跃 Work、租约排空与在线卸载尚未接入，此方法只用于已停流的进程退出。
func (r *Registry) Close(ctx context.Context) error {
	r.lifecycle.Lock()
	defer r.lifecycle.Unlock()
	var problems []error
	for i := len(r.order) - 1; i >= 0; i-- {
		id := r.order[i]
		r.mu.RLock()
		item := r.loaded[id]
		r.mu.RUnlock()
		if item == nil {
			continue
		}
		if err := r.saveState(ctx, item.host.manifest, "draining", ""); err != nil {
			problems = append(problems, err)
		}
		r.dispatch.Unregister(id)
		if err := closeModule(ctx, item.module); err != nil {
			problems = append(problems, fmt.Errorf("close %s: %w", id, err))
			continue
		}
		r.mu.Lock()
		delete(r.loaded, id)
		r.mu.Unlock()
		if err := r.saveState(ctx, item.host.manifest, "closed", ""); err != nil {
			problems = append(problems, err)
		}
	}
	r.mu.Lock()
	remaining := r.order[:0]
	for _, id := range r.order {
		if r.loaded[id] != nil {
			remaining = append(remaining, id)
		}
	}
	r.order = remaining
	r.mu.Unlock()
	return errors.Join(problems...)
}

func closeModule(ctx context.Context, module host.Module) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- module.Close(ctx) }()
	select {
	case err := <-done:
		if errors.Is(err, context.DeadlineExceeded) {
			return errs.Wrap(err, errs.Timeout, "plugin_close_timeout", "插件关闭超时")
		}
		return err
	case <-ctx.Done():
		return errs.Wrap(ctx.Err(), errs.Timeout, "plugin_close_timeout", "插件关闭超时")
	}
}

func sortedKeys[V any](items map[string]V) []string {
	keys := make([]string, 0, len(items))
	for key := range items {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
