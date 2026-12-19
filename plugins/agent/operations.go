package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/contract/roles/runtime"
	"github.com/wqfc09/unimi/core/contract/slots"
)

type IdentityInput struct {
	Label     string `json:"label"`
	Instance  string `json:"instance"`
	Workspace string `json:"workspace"`
	Mode      string `json:"mode"`
	Model     string `json:"model,omitempty"`
	Resident  bool   `json:"resident,omitempty"`
}
type IdentityOutput struct {
	Identity string `json:"identity"`
}
type InstanceInput struct {
	Instance string `json:"instance"`
	Deep     bool   `json:"deep,omitempty"`
}
type Instance struct {
	ID      string          `json:"id"`
	Driver  string          `json:"driver"`
	Node    string          `json:"node"`
	Label   string          `json:"label"`
	Enabled bool            `json:"enabled"`
	Caps    *runtime.Caps   `json:"caps,omitempty"`
	Status  *runtime.Status `json:"status,omitempty"`
}
type InstanceOutput struct {
	Instances []Instance `json:"instances"`
}
type ThreadInput struct {
	Thread string `json:"thread"`
}
type ThreadStartInput struct {
	Identity    string `json:"identity"`
	Task        string `json:"task"`
	Snapshot    string `json:"snapshot,omitempty"`
	Session     string `json:"session,omitempty"`
	ComputeMode string `json:"compute_mode,omitempty"`
	ComputeNode string `json:"compute_node,omitempty"`
	// SourceNode、TargetNode 与 Revision 是跨节点 Storage 取件的显式逻辑引用。
	// 它们不能携带宿主路径、秘密或 provider 原生编号。
	SourceNode string `json:"source_node,omitempty"`
	TargetNode string `json:"target_node,omitempty"`
	Revision   string `json:"revision,omitempty"`
	// Node is retained as a request alias for clients that used exec.run's
	// spelling before thread slot selection became explicit.
	Node string `json:"node,omitempty"`
}
type ThreadListInput struct {
	Workspace string `json:"workspace"`
	Identity  string `json:"identity,omitempty"`
}
type ThreadListOutput struct {
	Threads []Thread `json:"threads"`
}
type Thread struct {
	ID                string                  `json:"id"`
	Work              string                  `json:"work,omitempty"`
	Identity          string                  `json:"identity"`
	Instance          string                  `json:"instance"`
	Workspace         string                  `json:"workspace"`
	State             string                  `json:"state"`
	BackgroundPending bool                    `json:"background_pending"`
	Version           int64                   `json:"version"`
	ComputeMode       string                  `json:"compute_mode,omitempty"`
	ComputeNode       string                  `json:"compute_node,omitempty"`
	StorageNode       string                  `json:"storage_node,omitempty"`
	Selection         []slots.SelectionRecord `json:"selection,omitempty"`
	Turns             []Turn                  `json:"turns"`
	Requests          []Request               `json:"requests"`
	ObservationError  *errs.Error             `json:"observation_error,omitempty"`
}
type Turn struct {
	ID             string `json:"id"`
	Ordinal        int    `json:"ordinal"`
	State          string `json:"state"`
	FailureKind    string `json:"failure_kind,omitempty"`
	FailureMessage string `json:"failure_message,omitempty"`
	RetryAt        *int64 `json:"retry_at,omitempty"`
}
type Request struct {
	ID      string           `json:"id"`
	Kind    string           `json:"kind"`
	Title   string           `json:"title"`
	State   string           `json:"state"`
	Options []runtime.Option `json:"options"`
}
type TurnInput struct {
	Thread  string `json:"thread"`
	Message string `json:"message"`
}
type TurnOutput struct {
	Turn  string `json:"turn"`
	State string `json:"state"`
}
type RespondInput struct {
	Request  string            `json:"request"`
	OptionID string            `json:"option_id"`
	Text     string            `json:"text,omitempty"`
	Fields   map[string]string `json:"fields,omitempty"`
}

func (m *Module) Definitions() []op.Def {
	return []op.Def{
		{Name: "agent.instance.list", Summary: "列出固定的运行时实例与能力", Risk: op.RiskRead, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Input: struct{}{}, Output: InstanceOutput{}, Handler: m.instanceList},
		{Name: "agent.instance.probe", Summary: "无会话副作用探测运行时", Risk: op.RiskRead, Mode: op.ModeWork, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Input: InstanceInput{}, Output: runtime.Status{}, Handler: m.instanceProbe},
		{Name: "agent.identity.register", Summary: "登记绑定 Workspace 的 Agent 身份", Risk: op.RiskAdmin, Mode: op.ModeSync, Idempotency: op.IdemKeyed, Visibility: op.VisSearch, Input: IdentityInput{}, Output: IdentityOutput{}, Handler: m.identityRegister},
		{Name: "agent.thread.start", Summary: "核验快照与沙箱后启动线程", Risk: op.RiskExec, Mode: op.ModeWork, Idempotency: op.IdemKeyed, Visibility: op.VisSearch, Input: ThreadStartInput{}, Output: Thread{}, Handler: m.threadStart},
		{Name: "agent.thread.get", Summary: "读取持久线程、回合与开放请求", Risk: op.RiskRead, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Input: ThreadInput{}, Output: Thread{}, Handler: m.threadGet},
		{Name: "agent.thread.list", Summary: "列出可访问 Workspace 的线程", Risk: op.RiskRead, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Input: ThreadListInput{}, Output: ThreadListOutput{}, Handler: m.threadList},
		{Name: "agent.item.list", Summary: "分页读取消息，默认隐藏思考与工具结果；verbose 可查看工具结果", Risk: op.RiskRead, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Input: ItemListInput{}, Output: ItemListOutput{}, Handler: m.itemList},
		{Name: "agent.thread.complete", Summary: "核验交接并确认释放线程执行资源", Risk: op.RiskWrite, Mode: op.ModeWork, Idempotency: op.IdemNatural, Visibility: op.VisAlways, Input: CompleteInput{}, Output: CompleteOutput{}, Handler: m.threadComplete},
		{Name: "agent.turn.start", Summary: "在空闲线程开始回合", Risk: op.RiskExec, Mode: op.ModeSync, Idempotency: op.IdemKeyed, Visibility: op.VisSearch, Input: TurnInput{}, Output: TurnOutput{}, Handler: m.turnStart},
		{Name: "agent.turn.steer", Summary: "运行中插话或持久排到下一回合", Risk: op.RiskExec, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Input: TurnInput{}, Output: TurnOutput{}, Handler: m.turnSteer},
		{Name: "agent.turn.interrupt", Summary: "请求中断并等待运行时确认", Risk: op.RiskWrite, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Input: ThreadInput{}, Output: TurnOutput{}, Handler: m.turnInterrupt},
		{Name: "agent.request.respond", Summary: "用运行时原选项 ID 回答请求", Risk: op.RiskWrite, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Input: RespondInput{}, Output: Request{}, Handler: m.requestRespond},
	}
}
func recordError(err error, kind string) error {
	if errors.Is(err, sql.ErrNoRows) {
		return errs.New(errs.NotFound, kind+"_not_found", "未找到对应的 Agent 记录")
	}
	return storage(err)
}
func newID(prefix string) string { return prefix + ulid.Make().String() }
func now() int64                 { return time.Now().UTC().UnixMilli() }
func (m *Module) workspace(ctx context.Context, id string) (host.WorkspaceData, error) {
	if _, err := m.h.Principal(ctx); err != nil {
		return host.WorkspaceData{}, err
	}
	if id == "" {
		return host.WorkspaceData{}, errs.New(errs.Precondition, "workspace_required", "Agent 执行需要登记的 Workspace")
	}
	resource, err := m.h.Resources().Get(ctx, host.ResourceRef{Kind: "workspace", ID: id})
	if err != nil {
		return host.WorkspaceData{}, err
	}
	var data host.WorkspaceData
	if err = json.Unmarshal(resource.Data, &data); err != nil {
		return data, storage(err)
	}
	return data, nil
}
func (m *Module) instanceList(ctx context.Context, _ any, _ host.WorkHandle) (any, error) {
	if _, err := m.h.Principal(ctx); err != nil {
		return nil, err
	}
	rows, err := m.store.DB().QueryContext(ctx, `SELECT id,driver,node,label,enabled,caps,status FROM p_agent_runtime_instance ORDER BY id`)
	if err != nil {
		return nil, storage(err)
	}
	defer rows.Close()
	result := InstanceOutput{Instances: []Instance{}}
	for rows.Next() {
		var r Instance
		var caps, status sql.NullString
		if err = rows.Scan(&r.ID, &r.Driver, &r.Node, &r.Label, &r.Enabled, &caps, &status); err != nil {
			return nil, storage(err)
		}
		if caps.Valid {
			if err = json.Unmarshal([]byte(caps.String), &r.Caps); err != nil {
				return nil, storage(err)
			}
		}
		if status.Valid {
			if err = json.Unmarshal([]byte(status.String), &r.Status); err != nil {
				return nil, storage(err)
			}
		}
		result.Instances = append(result.Instances, r)
	}
	return result, rows.Err()
}
func (m *Module) instanceProbe(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
	if _, err := m.h.Principal(ctx); err != nil {
		return nil, err
	}
	in := args.(InstanceInput)
	if in.Deep {
		return nil, errs.New(errs.Precondition, "deep_probe_unavailable", "当前仅支持无副作用的能力探测")
	}
	info, status, err := m.inspectInstance(ctx, in.Instance)
	if err != nil {
		return nil, err
	}

	_, err = m.store.DB().ExecContext(ctx, `UPDATE p_agent_runtime_instance SET caps=?,caps_version=?,bridge=?,status=?,probed_at=? WHERE id=?`, encode(info.Caps), info.Version, info.Name, encode(status), now(), in.Instance)
	if err != nil {
		return nil, storage(err)
	}
	return status, nil
}
func (m *Module) identityRegister(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
	in := args.(IdentityInput)
	if strings.TrimSpace(in.Label) == "" {
		return nil, errs.New(errs.InvalidInput, "label_required", "身份需要名称")
	}
	if in.Resident {
		return nil, errs.New(errs.Precondition, "resident_unavailable", "MVP 尚未实现常驻 Agent")
	}
	if _, err := m.workspace(ctx, in.Workspace); err != nil {
		return nil, err
	}
	caller, err := m.h.Caller(ctx)
	if err != nil {
		return nil, err
	}
	parent, err := m.registrationParent(ctx, caller, in.Workspace)
	if err != nil {
		return nil, err
	}
	info, _, err := m.inspectInstance(ctx, in.Instance)
	if err != nil {
		return nil, err
	}
	if !nativeMode(info.Caps, in.Mode) {
		return nil, errs.New(errs.Precondition, "mode_not_native", "权限模式未列在运行时后端能力中")
	}
	if in.Model == "" {
		in.Model = "default"
	}
	id := strings.ToLower(newID("agt_"))
	var parentValue any
	if parent != "" {
		parentValue = parent
	}
	_, err = m.store.DB().ExecContext(ctx, `INSERT INTO p_agent_identity(id,label,instance,workspace,model,mode,parent,created_at) VALUES(?,?,?,?,?,?,?,?)`, id, in.Label, in.Instance, in.Workspace, in.Model, in.Mode, parentValue, now())
	if err != nil {
		return nil, storage(err)
	}
	return IdentityOutput{Identity: id}, nil
}
func nativeMode(c runtime.Caps, mode string) bool {
	for _, v := range c.Approvals.NativeModes {
		if v == mode {
			return true
		}
	}
	return false
}
func (m *Module) threadStart(ctx context.Context, args any, w host.WorkHandle) (any, error) {
	m.mu.Lock()
	thread, done, err := m.launchThread(ctx, args.(ThreadStartInput), w)
	m.mu.Unlock()
	if err != nil {
		return nil, err
	}
	select {
	case <-done:
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.get(ctx, thread, false)
	case <-m.ctx.Done():
		return nil, errs.New(errs.UnknownOutcome, "agent_host_stopped", "宿主已退出，线程执行资源仍需核对")
	case <-ctx.Done():
		return nil, errs.New(errs.UnknownOutcome, "agent_wait_interrupted", "等待线程收尾被中断，资源仍需核对")
	}
}
func (m *Module) threadGet(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.get(ctx, args.(ThreadInput).Thread, true)
}
func (m *Module) get(ctx context.Context, id string, authorize bool) (Thread, error) {
	var t Thread
	var selection string
	if err := m.store.DB().QueryRowContext(ctx, `SELECT id,coalesce(work,''),identity,instance,coalesce(workspace,''),state,background_pending,version,coalesce(compute_mode,'auto'),coalesce(compute_node,''),coalesce(storage_node,''),coalesce(slot_selection,'[]') FROM p_agent_thread WHERE id=?`, id).Scan(&t.ID, &t.Work, &t.Identity, &t.Instance, &t.Workspace, &t.State, &t.BackgroundPending, &t.Version, &t.ComputeMode, &t.ComputeNode, &t.StorageNode, &selection); err != nil {
		return t, recordError(err, "thread")
	}
	if err := json.Unmarshal([]byte(selection), &t.Selection); err != nil {
		return t, storage(err)
	}
	if authorize {
		if _, err := m.workspace(ctx, t.Workspace); err != nil {
			return t, err
		}
	}
	if observedErr := m.watchErr[id]; observedErr != nil {
		t.ObservationError = errs.Normalize(observedErr)
	}
	t.Turns = []Turn{}
	t.Requests = []Request{}
	rows, err := m.store.DB().QueryContext(ctx, `SELECT id,ordinal,state,coalesce(failure_kind,''),coalesce(failure_msg,''),retry_at FROM p_agent_turn WHERE thread=? ORDER BY ordinal`, id)
	if err != nil {
		return t, storage(err)
	}
	for rows.Next() {
		var turn Turn
		if err = rows.Scan(&turn.ID, &turn.Ordinal, &turn.State, &turn.FailureKind, &turn.FailureMessage, &turn.RetryAt); err != nil {
			rows.Close()
			return t, storage(err)
		}
		t.Turns = append(t.Turns, turn)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return t, storage(err)
	}
	rows, err = m.store.DB().QueryContext(ctx, `SELECT id,kind,title,state,options FROM p_agent_request WHERE thread=? AND state IN ('open','not_resumable') ORDER BY opened_at,id`, id)
	if err != nil {
		return t, storage(err)
	}
	defer rows.Close()
	for rows.Next() {
		var req Request
		var options string
		if err = rows.Scan(&req.ID, &req.Kind, &req.Title, &req.State, &options); err != nil {
			return t, storage(err)
		}
		if err = json.Unmarshal([]byte(options), &req.Options); err != nil {
			return t, storage(err)
		}
		t.Requests = append(t.Requests, req)
	}
	return t, rows.Err()
}
func (m *Module) threadList(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
	in := args.(ThreadListInput)
	if _, err := m.workspace(ctx, in.Workspace); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	rows, err := m.store.DB().QueryContext(ctx, `SELECT id FROM p_agent_thread WHERE workspace=? AND (?='' OR identity=?) ORDER BY started_at,id`, in.Workspace, in.Identity, in.Identity)
	if err != nil {
		return nil, storage(err)
	}
	var list []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return nil, storage(err)
		}
		list = append(list, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, storage(err)
	}
	out := ThreadListOutput{Threads: []Thread{}}
	for _, id := range list {
		t, err := m.get(ctx, id, false)
		if err != nil {
			return nil, err
		}
		out.Threads = append(out.Threads, t)
	}
	return out, nil
}
