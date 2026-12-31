// Package dispatch 统一处理操作身份、授权、Gate、调用树和错误投影。
package dispatch

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/wqfc09/unimi/core/contract/envelope"
	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/obs"
	"github.com/wqfc09/unimi/core/core/work"
)

type registered struct {
	plugin string
	def    op.Def
}

// Dispatcher 保存已经成功登记的操作；插件生命周期由 registry 管理。
type Dispatcher struct {
	mu            sync.RWMutex
	operations    map[string]registered
	gates         []host.Gate
	gateOwners    map[string]string
	db            *sql.DB
	recorder      *obs.Recorder
	node          string
	work          *work.Manager
	configVersion func() int64
	authorizer    authz.Authorizer
	preparer      Preparer
}

// New 创建本节点流水线，所有操作共享一个持久化记录器。
func New(db *sql.DB, recorder *obs.Recorder, node string, authorizer authz.Authorizer) *Dispatcher {
	return &Dispatcher{operations: map[string]registered{}, gateOwners: map[string]string{}, db: db, recorder: recorder, node: node, authorizer: authorizer}
}

// BindWork 在启动阶段接入持久化任务管理器。
func (d *Dispatcher) BindWork(manager *work.Manager) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.work = manager
}

// BindConfigVersion 绑定当前配置版本，新调用读取一次并固定给Work。
func (d *Dispatcher) BindConfigVersion(version func() int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.configVersion = version
}

// Risk 返回本机已登记操作的风险；缺失时不能把远端操作假定为只读。
func (d *Dispatcher) Risk(name string) (op.Risk, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	reg, found := d.operations[name]
	return reg.def.Risk, found
}

// Register 登记一个操作；插件加载使用 Publish 一次性发布完整清单。
func (d *Dispatcher) Register(plugin string, def op.Def) error {
	return d.Publish(plugin, []op.Def{def}, nil)
}

func validateDef(plugin string, def op.Def) error {
	if plugin == "" || def.Name == "" || def.Summary == "" || def.Handler == nil {
		return errs.New(errs.InvalidInput, "invalid_operation", "操作缺少提供者、名称、说明或处理函数")
	}
	if def.Timeout < 0 || def.Timeout > 60*time.Second {
		return errs.New(errs.InvalidInput, "invalid_timeout", "同步操作预算必须在零至六十秒之间")
	}
	if def.Mode != op.ModeSync && def.Mode != op.ModeWork {
		return errs.New(errs.InvalidInput, "invalid_mode", "操作模式无效")
	}
	switch def.Risk {
	case op.RiskRead, op.RiskWrite, op.RiskExec, op.RiskExternal, op.RiskDestructive, op.RiskAdmin:
	default:
		return errs.New(errs.InvalidInput, "invalid_risk", "操作风险等级无效")
	}
	switch def.Idempotency {
	case op.IdemNatural, op.IdemKeyed, op.IdemNone:
	default:
		return errs.New(errs.InvalidInput, "invalid_idempotency", "操作幂等声明无效")
	}
	switch def.Visibility {
	case op.VisAlways, op.VisSearch, op.VisInternal:
	default:
		return errs.New(errs.InvalidInput, "invalid_visibility", "操作可见性无效")
	}
	if def.Input != nil {
		t := reflect.TypeOf(def.Input)
		if t.Kind() == reflect.Pointer {
			t = t.Elem()
		}
		if t.Kind() != reflect.Struct {
			return errs.New(errs.InvalidInput, "invalid_input_type", "输入定义必须是结构体")
		}
	}
	return nil
}

// Publish 在一次锁内完成冲突检查与发布，失败不会留下部分操作或检查器。
func (d *Dispatcher) Publish(plugin string, defs []op.Def, gates []host.Gate) error {
	for _, def := range defs {
		if err := validateDef(plugin, def); err != nil {
			return err
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	names := map[string]bool{}
	for _, def := range defs {
		if _, exists := d.operations[def.Name]; exists || names[def.Name] {
			return errs.New(errs.Conflict, "operation_exists", "操作已登记")
		}
		names[def.Name] = true
	}
	gateNames := map[string]bool{}
	for _, g := range gates {
		if g == nil || g.Name() == "" {
			return errs.New(errs.InvalidInput, "invalid_gate", "检查器需要名称")
		}
		if _, exists := d.gateOwners[g.Name()]; exists || gateNames[g.Name()] {
			return errs.New(errs.Conflict, "gate_exists", "检查器已登记")
		}
		gateNames[g.Name()] = true
	}
	for _, def := range defs {
		d.operations[def.Name] = registered{plugin, def}
	}
	for _, g := range gates {
		d.gates = append(d.gates, g)
		d.gateOwners[g.Name()] = plugin
	}
	return nil
}

// AddGate 登记 Core 的检查器；插件的检查器随 Publish 一起登记。
func (d *Dispatcher) AddGate(g host.Gate) error { return d.Publish("core", nil, []host.Gate{g}) }

// Unregister 撤下提供者的新调用入口；调用方必须先完成活动任务排空。
func (d *Dispatcher) Unregister(plugin string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for name, reg := range d.operations {
		if reg.plugin == plugin {
			delete(d.operations, name)
		}
	}
	kept := d.gates[:0]
	for _, g := range d.gates {
		if d.gateOwners[g.Name()] == plugin {
			delete(d.gateOwners, g.Name())
		} else {
			kept = append(kept, g)
		}
	}
	d.gates = kept
}

// Call 执行统一流水线；长任务立即返回引用，由完成回调记录终态。
func (d *Dispatcher) Call(ctx context.Context, req op.Request) op.Result {
	return d.call(ctx, req, ids.NewOp(), obs.Context(ctx).Op, "cli")
}

// CallFromMCP 由已认证的 MCP 入口标记调用来源，沿用相同的授权与执行流程。
func (d *Dispatcher) CallFromMCP(ctx context.Context, req op.Request) op.Result {
	return d.call(ctx, req, ids.NewOp(), obs.Context(ctx).Op, "mcp")
}

// CallFromNode 保留已验签信封的操作编号；远端 parent 只记录调用关系，不授予内部操作权限。
// id 与 parent 的格式由节点信封入口校验，本方法仅接受已认证的节点上下文。
func (d *Dispatcher) CallFromNode(ctx context.Context, id, parent ids.OpID, req op.Request) op.Result {
	if p := authz.Identity(ctx); p.ID == "" || p.ViaNode == "" {
		return op.Result{Op: id, Err: errs.New(errs.PermissionDenied, "node_identity_required", "需要已认证的节点入口")}
	}
	return d.call(ctx, req, id, parent, "node")
}

// nodeSyncOperation is the narrow allowlist for internal operations that a
// trusted peer may invoke for event repair or snapshot transfer. Keeping this
// list here prevents a remote caller from turning the node entry point into a
// general-purpose internal operation gateway.
func nodeSyncOperation(name string) bool {
	switch name {
	case envelope.SyncSummary, envelope.SyncPull, envelope.SyncResync, envelope.SnapshotFetch, envelope.SnapshotInspect, "workspace.restore_file":
		return true
	default:
		return false
	}
}

func (d *Dispatcher) call(ctx context.Context, req op.Request, id, recordedParent ids.OpID, entry string) (result op.Result) {
	parent := obs.Context(ctx)
	result.Op = id
	d.mu.RLock()
	reg, found := d.operations[req.Name]
	gates := append([]host.Gate(nil), d.gates...)
	manager := d.work
	versionSource := d.configVersion
	prepare := d.preparer
	d.mu.RUnlock()
	version := int64(1)
	if versionSource != nil {
		version = versionSource()
	}
	inbound := entry == "node"
	principal := authz.Identity(ctx)
	if principal.ViaNode != "" {
		entry = "node"
	}
	if parent.Op != "" && !inbound {
		entry = "internal"
	}
	var err error
	handlerStarted := false
	asynchronous := false
	ctx, err = d.recorder.Begin(ctx, obs.Meta{Op: id, Parent: recordedParent, Node: d.node, Module: reg.plugin, Name: req.Name, Entry: entry, Principal: principal.ID, Client: principal.Client, ViaNode: principal.ViaNode})
	if err != nil {
		if inbound {
			// 唯一操作编号由数据库仲裁；重连后的同一请求也不能再次执行。
			var owner, via, name string
			lookup := d.db.QueryRowContext(ctx, `SELECT COALESCE(principal,''),COALESCE(via_node,''),name FROM op_log WHERE id=?`, id).Scan(&owner, &via, &name)
			if lookup == nil {
				if owner != principal.ID || via != principal.ViaNode || name != req.Name {
					err = errs.New(errs.PermissionDenied, "operation_identity_conflict", "操作编号已属于其他请求")
				} else {
					failure := errs.New(errs.UnknownOutcome, "operation_already_received", "操作已经接收，请查询原操作状态")
					failure.SideEffect = errs.SideEffectPossible
					err = failure
				}
			}
		}
		result.Err = errs.Normalize(err)
		result.Err.Op = id
		return
	}
	// 只捕获插件处理路径的 panic，确保调用不会留下假的运行中状态。
	defer func() {
		if v := recover(); v != nil {
			result.Data = nil
			result.Err = errs.Wrap(fmt.Errorf("handler panic: %v", v), errs.Internal, "handler_panic", "插件执行异常")
			if handlerStarted && reg.def.Risk != op.RiskRead {
				result.Err.SideEffect = errs.SideEffectPossible
			}
		}
		if result.Op == "" {
			result.Op = id
		}
		if result.Err != nil {
			copy := *result.Err
			result.Err = &copy
			result.Err.Op = result.Op
		}
		if asynchronous {
			return
		}
		if endErr := d.recorder.End(ctx, result.Err); endErr != nil {
			if result.Err == nil {
				result.Err = errs.Wrap(endErr, errs.UnknownOutcome, "result_not_recorded", "无法持久化操作结果，请查询原操作")
				result.Err.SideEffect = errs.SideEffectPossible
				result.Err.Op = id
			}
		}
	}()
	fail := func(e error) op.Result { result.Err = errs.Normalize(e); return result }
	if !found {
		return fail(errs.New(errs.NotFound, "operation_not_found", "操作不存在"))
	}
	if principal.SystemPlugin != "" && (reg.plugin != principal.SystemPlugin || reg.def.Visibility != op.VisInternal) {
		return fail(errs.New(errs.PermissionDenied, "system_plugin_scope", "系统插件主体只能调用自身的 internal 操作"))
	}
	if reg.def.Visibility == op.VisInternal && ((!inbound && parent.Op == "") || (inbound && !nodeSyncOperation(req.Name))) {
		return fail(errs.New(errs.PermissionDenied, "internal_operation", "该操作只允许内部调用"))
	}
	if !req.Deadline.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, req.Deadline)
		defer cancel()
	}
	if ctx.Err() != nil {
		return fail(errs.New(errs.Timeout, "deadline_before_execution", "请求在执行前已到期"))
	}
	args, err := decode(req.Args, reg.def.Input)
	if err != nil {
		return fail(err)
	}
	prepared := Prepared{Args: args}
	if prepare != nil {
		prepared, err = prepare(ctx, reg.def, args)
		if err != nil {
			if auditErr := authz.Audit(ctx, d.db, id, req.Name, reg.def.Risk, "denied", errs.Normalize(err).Code); auditErr != nil {
				return fail(auditErr)
			}
			return fail(err)
		}
	} else if reg.def.Resource != nil {
		prepared.Resources = reg.def.Resource(args)
	}
	args = prepared.Args
	if prepared.Workspace != "" {
		if _, err := d.db.ExecContext(ctx, `UPDATE op_log SET target=? WHERE id=?`, prepared.Workspace, id); err != nil {
			return fail(errs.Wrap(err, errs.Unavailable, "operation_scope_unavailable", "无法保存操作授权范围"))
		}
	}
	access := authz.Request{Node: d.node, Operation: req.Name, Risk: reg.def.Risk, Resources: prepared.Resources}
	if err = d.authorizer.Check(ctx, access); err != nil {
		if auditErr := authz.Audit(ctx, d.db, id, req.Name, reg.def.Risk, "denied", errs.Normalize(err).Code); auditErr != nil {
			return fail(auditErr)
		}
		return fail(err)
	}
	gateRequest := req
	if prepare != nil {
		gateRequest.Args = json.RawMessage(`{}`)
		if reg.def.Input != nil {
			gateRequest.Args, err = json.Marshal(prepared.Args)
			if err != nil {
				return fail(errs.Wrap(err, errs.Internal, "prepared_arguments_encode_failed", "无法编码规范化操作参数"))
			}
		}
	}
	for _, g := range gates {
		if err = g.Check(ctx, reg.def, gateRequest); err != nil {
			if auditErr := authz.Audit(ctx, d.db, id, req.Name, reg.def.Risk, "denied", errs.Normalize(err).Code); auditErr != nil {
				return fail(auditErr)
			}
			return fail(err)
		}
	}
	if reg.def.Idempotency == op.IdemKeyed && req.IdempotencyKey == "" {
		return fail(errs.New(errs.InvalidInput, "idempotency_key_required", "操作需要幂等键"))
	}
	if (reg.def.Mode == op.ModeWork || reg.def.Idempotency == op.IdemKeyed) && manager == nil {
		return fail(errs.New(errs.Precondition, "work_not_ready", "长任务执行器尚未接入"))
	}
	if reg.def.Risk != op.RiskRead {
		if err = authz.Audit(ctx, d.db, id, req.Name, reg.def.Risk, "allowed", ""); err != nil {
			return fail(err)
		}
	}
	if reg.def.Mode == op.ModeWork {
		spec := work.Spec{Op: id, Name: req.Name, Plugin: reg.plugin, ProviderRef: reg.plugin, Principal: authz.Identity(ctx).ID, Workspace: prepared.Workspace, ConfigVersion: version}
		if reg.def.Idempotency == op.IdemKeyed {
			spec.IdempotencyKey = req.IdempotencyKey
		}
		if prepared.WorkScope != "" {
			if prepared.PersistPlan {
				spec.Plan = gateRequest.Args
			}
			// 远程 Workspace 不登记为入口机的本地资源。任务归属与请求摘要随创建事务写入。
			spec.ProviderRef = fmt.Sprintf("%s:%s:%x", reg.plugin, prepared.WorkScope, sha256.Sum256(gateRequest.Args))
			if spec.IdempotencyKey != "" {
				spec.IdempotencyKey = prepared.WorkScope + ":" + spec.IdempotencyKey
			}
			spec.OnReplay = func(replayCtx context.Context, original ids.OpID) error {
				var ref string
				if err := d.db.QueryRowContext(replayCtx, "SELECT provider_ref FROM work WHERE op=?", original).Scan(&ref); err != nil {
					return err
				}
				if ref != spec.ProviderRef {
					return errs.New(errs.Conflict, "work_request_mismatch", "请勿用相同的幂等键提交不同的批次")
				}
				return nil
			}
			ctx = prepared.WorkContext
		} else if prepare != nil || principal.TokenHash != "" {
			spec.OnReplay = func(replayCtx context.Context, original ids.OpID) error {
				var workspace string
				replayErr := d.db.QueryRowContext(replayCtx, `SELECT COALESCE(workspace,'') FROM work WHERE op=?`, original).Scan(&workspace)
				if errors.Is(replayErr, sql.ErrNoRows) && principal.ViaNode == "" && principal.TokenHash == "" {
					return nil
				}
				if errors.Is(replayErr, sql.ErrNoRows) || (replayErr == nil && workspace == "" && (principal.ViaNode != "" || principal.TokenHash != "")) {
					replayErr = errs.New(errs.PermissionDenied, "work_scope_unavailable", "原任务没有可授权的工作区归属")
				}
				if replayErr == nil {
					originalAccess := access
					originalAccess.Resources = nil
					if workspace != "" {
						originalAccess.Resources = []string{workspace}
					}
					replayErr = d.authorizer.Check(replayCtx, originalAccess)
				}
				if replayErr != nil {
					if auditErr := authz.Audit(replayCtx, d.db, id, req.Name, reg.def.Risk, "denied", errs.Normalize(replayErr).Code); auditErr != nil {
						return auditErr
					}
				}
				return replayErr
			}
		}
		spec.OnDone = func(done context.Context, final op.Result) error { return d.recorder.End(done, final.Err) }
		result = manager.Start(ctx, spec, reg.def.Handler, args)
		// Work与op_log在一个事务中关联；即使幂等应答保存失败，也由真实worker收尾。
		check, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		var workID sql.NullString
		if err := d.db.QueryRowContext(check, `SELECT work FROM op_log WHERE id=?`, id).Scan(&workID); err != nil {
			asynchronous = true
			result.Err = errs.Wrap(err, errs.UnknownOutcome, "work_start_unknown", "无法确认长任务启动结果，请查询原操作")
			result.Err.SideEffect = errs.SideEffectPossible
		} else {
			asynchronous = workID.Valid && workID.String != ""
		}
		return result
	}
	execute := func() op.Result {
		budget := reg.def.Timeout
		if prepared.WorkStepTimeout > 0 {
			budget = prepared.WorkStepTimeout
		}
		if budget == 0 {
			budget = 10 * time.Second
		}
		callCtx, cancel := context.WithTimeout(ctx, budget)
		defer cancel()
		handlerStarted = true
		data, err := reg.def.Handler(callCtx, args, nil)
		failure := errs.Normalize(err)
		var typed *errs.Error
		if failure != nil && !errors.As(err, &typed) && reg.def.Risk != op.RiskRead {
			failure.SideEffect = errs.SideEffectPossible
		}
		return op.Result{Op: id, Data: data, Err: failure}
	}
	if reg.def.Idempotency == op.IdemKeyed {
		return manager.Idempotent(ctx, authz.Identity(ctx).ID, req.IdempotencyKey, req.Name, id, nil, execute)
	}
	return execute()
}

func decode(raw json.RawMessage, template any) (any, error) {
	if !utf8.Valid(raw) {
		return nil, errs.New(errs.InvalidInput, "invalid_utf8", "请求参数必须是有效UTF-8")
	}
	if len(raw) == 0 {
		raw = json.RawMessage(`{}`)
	}
	if template == nil {
		var value map[string]json.RawMessage
		if err := json.Unmarshal(raw, &value); err != nil || value == nil {
			return nil, errs.New(errs.InvalidInput, "invalid_arguments", "参数必须是 JSON 对象")
		}
		if len(value) != 0 {
			return nil, errs.New(errs.InvalidInput, "unexpected_arguments", "操作不接受参数")
		}
		return nil, nil
	}
	typ := reflect.TypeOf(template)
	pointer := typ.Kind() == reflect.Pointer
	if pointer {
		typ = typ.Elem()
	}
	value := reflect.New(typ)
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, errs.New(errs.InvalidInput, "invalid_arguments", "参数必须是 JSON 对象")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(value.Interface()); err != nil {
		return nil, errs.Wrap(err, errs.InvalidInput, "invalid_arguments", "参数类型不符合操作定义")
	}
	if err := validate(value.Elem(), fields); err != nil {
		return nil, err
	}
	if pointer {
		return value.Interface(), nil
	}
	return value.Elem().Interface(), nil
}
