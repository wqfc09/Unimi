package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/manifest"
	"github.com/wqfc09/unimi/core/contract/roles/runtime"
	"github.com/wqfc09/unimi/core/contract/roles/sandbox"
	"github.com/wqfc09/unimi/core/contract/slots"
)

// ThreadPreparation 在签发临时权限之前持久确定线程、资源与原始任务归属。
// 公开操作不能提供这些预留编号，Task 与临时凭据不写入副作用意图。
type ThreadPreparation struct {
	Thread, Identity, Instance, Node, Workspace, Snapshot string
	Checkout, Sandbox, CreatorRef, Mode, Model, StartWork string
	ComputeMode                                           slots.ComputeMode
	ComputeNode, StorageNode                              string
	SourceNode, TargetNode, Revision                      string
	Selection                                             *slots.SelectionRecord
	Replica                                               ReplicaBinding
}

// ReplicaBinding is a Core/provider-issued binding. Agent code only carries
// the opaque identifiers; it does not derive ownership or lease state.
type ReplicaBinding struct {
	ID, Baseline, Owner, Lease, State string
}

// ReplicaResolver resolves an already materialized Replica associated with a
// trusted checkout. An empty binding means this thread uses the legacy
// checkout-only path.
type ReplicaResolver func(context.Context, ThreadPreparation) (ReplicaBinding, error)

// PrepareThread 由可信宿主取得实际副本、沙箱与线程专属运行时。
// 内部副作用同样使用原始 Work 记录 Intent/Outcome；返回的 Spec 可能含临时授权，禁止持久化。
// 结果未知时不得重发准备或启动；宿主通过预留编号与原始意图核对已有资源。
type PrepareThread func(context.Context, *ThreadPreparation, host.WorkHandle) (runtime.Runtime, runtime.ThreadSpec, error)

func validateStoragePreparationInput(in ThreadStartInput) error {
	values := []struct {
		name, value string
	}{
		{"source_node", strings.TrimSpace(in.SourceNode)},
		{"target_node", strings.TrimSpace(in.TargetNode)},
		{"revision", strings.TrimSpace(in.Revision)},
	}
	set := 0
	for _, field := range values {
		if field.value != "" {
			set++
		}
	}
	if set == 0 || set == len(values) {
		return nil
	}
	return errs.New(errs.InvalidInput, "storage_preparation_reference_incomplete", "跨节点 Storage 准备必须同时提供 source_node、target_node 和 revision")
}

func (m *Module) launchThread(ctx context.Context, in ThreadStartInput, w host.WorkHandle) (string, <-chan struct{}, error) {
	if strings.TrimSpace(in.Task) == "" {
		return "", nil, errs.New(errs.InvalidInput, "task_required", "线程启动需要明确任务")
	}
	if err := validateStoragePreparationInput(in); err != nil {
		return "", nil, err
	}
	var b ThreadPreparation
	var parent sql.NullString
	var authorizedNodesJSON string
	if err := m.store.DB().QueryRowContext(ctx, `SELECT instance,workspace,mode,model,parent,coalesce(exec_nodes,'[]') FROM p_agent_identity WHERE id=?`, in.Identity).Scan(&b.Instance, &b.Workspace, &b.Mode, &b.Model, &parent, &authorizedNodesJSON); err != nil {
		return "", nil, recordError(err, "identity")
	}
	b.Identity = in.Identity
	ws, err := m.workspace(ctx, b.Workspace)
	if err != nil {
		return "", nil, err
	}
	if ws.State != "ready" && ws.State != "active" {
		return "", nil, errs.New(errs.Precondition, "workspace_unavailable", "Workspace 当前不可执行")
	}
	b.Snapshot = in.Snapshot
	b.SourceNode, b.TargetNode, b.Revision = strings.TrimSpace(in.SourceNode), strings.TrimSpace(in.TargetNode), strings.TrimSpace(in.Revision)
	if b.Snapshot == "" && ws.LatestSnapshot != nil {
		b.Snapshot = *ws.LatestSnapshot
	}
	if b.Snapshot == "" {
		return "", nil, errs.New(errs.Precondition, "snapshot_required", "执行前需要 Workspace 快照")
	}
	resource, err := m.h.Resources().Get(ctx, host.ResourceRef{Kind: "snapshot", ID: b.Snapshot, Workspace: b.Workspace})
	if err != nil {
		return "", nil, err
	}
	var snapshot host.SnapshotData
	if err = json.Unmarshal(resource.Data, &snapshot); err != nil {
		return "", nil, storage(err)
	}
	if snapshot.Workspace != b.Workspace || snapshot.Abandoned {
		return "", nil, errs.New(errs.Precondition, "snapshot_unavailable", "快照归属不符或已废弃")
	}
	role, err := m.h.Role(sandbox.Role)
	if err != nil {
		return "", nil, errs.New(errs.Precondition, "sandbox_unavailable", "尚无可用沙箱后端")
	}
	backend, ok := role.(sandbox.Backend)
	if !ok {
		return "", nil, errs.New(errs.Precondition, "sandbox_unavailable", "沙箱角色未实现契约")
	}
	status, err := backend.Probe(ctx)
	if err != nil || !status.Ready {
		return "", nil, errs.New(errs.Precondition, "sandbox_unavailable", "沙箱尚未通过可靠监督与整树停止准备检查")
	}
	info, runtimeStatus, err := m.inspectInstance(ctx, b.Instance)
	if err != nil {
		return "", nil, err
	}
	if !runtimeStatus.Ready {
		return "", nil, errs.New(errs.Precondition, "runtime_unavailable", "运行时环境尚未通过启动准备检查").With("reason", runtimeStatus.Reason)
	}
	if !nativeMode(info.Caps, b.Mode) {
		return "", nil, errs.New(errs.Precondition, "mode_not_native", "运行时不支持身份指定的权限模式")
	}
	if err = m.store.DB().QueryRowContext(ctx, `SELECT node FROM p_agent_runtime_instance WHERE id=?`, b.Instance).Scan(&b.Node); err != nil {
		return "", nil, recordError(err, "instance")
	}
	var authorizedNodes []string
	if err = json.Unmarshal([]byte(authorizedNodesJSON), &authorizedNodes); err != nil {
		return "", nil, storage(err)
	}
	if len(authorizedNodes) == 0 {
		// Legacy identities did not configure exec_nodes; their registered
		// runtime instance is the only trusted local candidate.
		authorizedNodes = []string{b.Node}
	}
	storageNode := ""
	for _, node := range m.configuredStorageNodes() {
		if node == b.Node {
			storageNode = node
			break
		}
	}
	if b.TargetNode != "" {
		// TargetNode 只能落在可信宿主声明的 Storage 候选集合内；请求
		// 不能借此扩展候选节点。
		if !containsNode(m.configuredStorageNodes(), b.TargetNode) {
			return "", nil, errs.New(errs.Unavailable, "storage_node_unavailable", "请求目标节点不在可信 Storage 候选集合内")
		}
		storageNode = b.TargetNode
	}
	requestedNode := strings.TrimSpace(in.ComputeNode)
	legacyNode := strings.TrimSpace(in.Node)
	if requestedNode != "" && legacyNode != "" && requestedNode != legacyNode {
		return "", nil, errs.New(errs.InvalidInput, "compute_node_conflict", "compute_node 与 node 指定了不同的算力节点")
	}
	if requestedNode == "" {
		requestedNode = legacyNode
	}
	computeMode, modeErr := computeMode(in.ComputeMode, requestedNode)
	if modeErr != nil {
		return "", nil, modeErr
	}
	selection, selectErr := m.selectCompute(ctx, ComputeSelectionInput{
		Mode:            computeMode,
		RequestedNode:   requestedNode,
		InstanceNode:    b.Node,
		StorageNode:     storageNode,
		CandidateNodes:  m.configuredComputeNodes(),
		AuthorizedNodes: authorizedNodes,
		RuntimeReady:    runtimeStatus.Ready,
		SandboxReady:    status.Ready,
	})
	if selectErr != nil {
		return "", nil, selectErr
	}
	b.ComputeMode, b.ComputeNode, b.StorageNode, b.Selection = computeMode, selection.Node, storageNode, &selection.Record
	caller, err := m.h.Caller(ctx)
	if err != nil {
		return "", nil, err
	}
	creator, err := m.resolveCreator(ctx, caller, in.Session, parent.String, b.Workspace)
	if err != nil {
		return "", nil, err
	}
	if m.config.PrepareThread == nil {
		return "", nil, errs.New(errs.Precondition, "agent_launch_unavailable", "尚未装配快照副本、沙箱与线程专属运行时的可信准备器")
	}
	// 跨节点请求必须先由可信 Storage/Replica 准备器物化目标副本。
	// 没有该装配时不能退回本地 PrepareThread，否则会创建一个看似成功
	// 的随机 checkout，让远端 Agent 在错误的基线上工作。
	if b.SourceNode != "" && b.TargetNode != "" && b.SourceNode != b.TargetNode && m.config.ReplicaPreparer == nil {
		return "", nil, errs.New(errs.Unavailable, "replica_preparation_unavailable", "跨节点 Agent 启动需要可信 Replica 准备器")
	}
	if w == nil || w.ID() == "" {
		return "", nil, errs.New(errs.Precondition, "agent_work_required", "Agent启动需要可记录副作用的原始持久任务")
	}
	b.Thread, b.Checkout, b.Sandbox = newID("thr_"), newID("co_"), newID("sbx_")
	b.CreatorRef, b.StartWork = creator.ref, string(w.ID())
	var first TurnOutput
	err = m.store.Tx(ctx, func(tx host.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO p_agent_thread(id,identity,instance,node,workspace,checkout,sandbox,replica_id,replica_baseline,replica_owner,replica_lease,compute_mode,compute_node,storage_node,slot_selection,state,work,started_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,'starting',?,?)`, b.Thread, b.Identity, b.Instance, b.Node, b.Workspace, b.Checkout, b.Sandbox, b.Replica.ID, b.Replica.Baseline, b.Replica.Owner, b.Replica.Lease, b.ComputeMode, b.ComputeNode, b.StorageNode, computeSelectionJSON(b.Selection), b.StartWork, now()); err != nil {
			return storage(err)
		}
		if err := saveCreator(ctx, tx, b.Thread, b.CreatorRef); err != nil {
			return err
		}
		var err error
		first, err = enqueueTx(ctx, tx, b.Thread, in.Task)
		return err
	})
	if err != nil {
		return "", nil, err
	}
	w.Stage("prepare_thread", nil)
	attempt, err := w.Intent("agent.thread.prepare", b)
	if err != nil {
		return b.Thread, nil, errs.Wrap(err, errs.UnknownOutcome, "agent_prepare_pending", "线程准备意图尚未确认，禁止自动重发")
	}
	if b.SourceNode != "" && b.TargetNode != "" && b.SourceNode != b.TargetNode && m.config.ReplicaPreparer != nil {
		if err := m.config.ReplicaPreparer(ctx, &b, w); err != nil {
			prepareErr := errs.Wrap(err, errs.UnknownOutcome, "agent_replica_prepare_pending", "跨节点 Replica 准备结果待核对，禁止自动重发")
			if outcomeErr := w.Outcome(attempt, map[string]string{"thread": b.Thread}, prepareErr); outcomeErr != nil {
				return b.Thread, nil, errs.Wrap(outcomeErr, errs.UnknownOutcome, "agent_prepare_pending", "跨节点 Replica 准备结果未持久确认")
			}
			return b.Thread, nil, prepareErr
		}
	}
	r, spec, prepareErr := m.config.PrepareThread(ctx, &b, w)
	if prepareErr == nil && m.config.ReplicaResolver != nil && b.Replica.ID == "" {
		b.Replica, prepareErr = m.config.ReplicaResolver(ctx, b)
	}
	// Persist a provider-issued binding even when PrepareThread reports an
	// unknown outcome. The recovery path needs the opaque Replica ID to avoid
	// orphaning a claimed materialization.
	if b.Replica.ID != "" {
		if b.Replica.Baseline == "" || b.Replica.Owner != b.Thread || b.Replica.Lease == "" {
			prepareErr = errs.New(errs.PermissionDenied, "agent_replica_binding_invalid", "线程只能绑定可信 owner 的完整 Replica lease")
		} else {
			result, updateErr := m.store.DB().ExecContext(ctx, `UPDATE p_agent_thread SET replica_id=?,replica_baseline=?,replica_owner=?,replica_lease=?,version=version+1 WHERE id=? AND state='starting'`, b.Replica.ID, b.Replica.Baseline, b.Replica.Owner, b.Replica.Lease, b.Thread)
			if updateErr != nil {
				prepareErr = errs.Wrap(updateErr, errs.UnknownOutcome, "agent_replica_binding_pending", "Replica 绑定结果尚未持久确认")
			} else if rows, rowsErr := result.RowsAffected(); rowsErr != nil || rows != 1 {
				if rowsErr != nil {
					prepareErr = errs.Wrap(rowsErr, errs.UnknownOutcome, "agent_replica_binding_pending", "Replica 绑定结果尚未持久确认")
				} else {
					prepareErr = errs.New(errs.UnknownOutcome, "agent_replica_binding_pending", "线程状态已改变，Replica 绑定结果尚未持久确认")
				}
			}
		}
	}
	if prepareErr != nil && r != nil && m.config.CompletionCleanup != nil {
		cleanupErr := m.config.CompletionCleanup(ctx, CompletionBinding{Thread: b.Thread, Identity: b.Identity, Instance: b.Instance, Node: b.Node, Workspace: b.Workspace, Checkout: b.Checkout, Sandbox: b.Sandbox, StartWork: b.StartWork, CreatorRef: b.CreatorRef, Replica: b.Replica}, w)
		if cleanupErr != nil {
			prepareErr = errs.Wrap(cleanupErr, errs.UnknownOutcome, "agent_prepare_cleanup_pending", "准备绑定失败，执行资源回收尚未确认")
		}
	}
	if prepareErr != nil {
		prepareErr = errs.Wrap(prepareErr, errs.UnknownOutcome, "agent_prepare_pending", "线程资源准备结果待核对，禁止自动重发")
	}
	if err = w.Outcome(attempt, map[string]string{"thread": b.Thread}, prepareErr); err != nil {
		return b.Thread, nil, errs.Wrap(err, errs.UnknownOutcome, "agent_prepare_pending", "准备结果未持久确认，禁止自动重发")
	}
	if prepareErr != nil {
		return b.Thread, nil, prepareErr
	}
	if r == nil || spec.Identity != b.Identity || spec.Policy.Mode != b.Mode || strings.TrimSpace(spec.Workdir) == "" || spec.Model.Route == "" || spec.Model.Route == "default" || spec.Policy.Sandbox == "" || spec.Policy.Sandbox == "none" {
		return b.Thread, nil, errs.New(errs.UnknownOutcome, "agent_prepared_binding_invalid", "准备器未返回匹配的隔离运行时与已解析模型，已准备资源需核对")
	}
	if contributor, ok := m.h.(host.Contributor); ok {
		for _, contribution := range contributor.Contribute(ctx, string(manifest.ContributionBrief), map[string]any{
			"thread":    b.Thread,
			"identity":  b.Identity,
			"workspace": b.Workspace,
			"snapshot":  b.Snapshot,
			"task":      in.Task,
		}) {
			if contribution.Err != nil {
				continue
			}
			if text := contributionText(contribution.Data); text != "" {
				if strings.TrimSpace(spec.Brief) != "" {
					spec.Brief += "\n\n"
				}
				spec.Brief += text
			}
		}
	}
	w.Stage("start_runtime_thread", nil)
	attempt, err = w.Intent("agent.thread.start", map[string]string{"thread": b.Thread, "sandbox": b.Sandbox})
	if err != nil {
		return b.Thread, nil, errs.Wrap(err, errs.UnknownOutcome, "agent_start_pending", "运行时启动意图未确认，禁止自动重发")
	}
	ref, startErr := r.StartThread(ctx, spec)
	if startErr != nil {
		startErr = errs.Wrap(startErr, errs.UnknownOutcome, "agent_start_pending", "运行时启动结果待核对，禁止自动重发")
	} else if ref.Instance == "" || ref.ID == "" || ref.NativeID == "" {
		startErr = errs.New(errs.UnknownOutcome, "agent_start_reference_invalid", "运行时返回的线程引用不完整，禁止自动重发")
	}
	if startErr == nil {
		_, err = m.store.DB().ExecContext(ctx, `UPDATE p_agent_thread SET runtime_instance=?,runtime_id=?,native_id=?,state='idle',version=version+1 WHERE id=? AND state='starting'`, ref.Instance, ref.ID, ref.NativeID, b.Thread)
		if err != nil {
			startErr = errs.Wrap(err, errs.UnknownOutcome, "agent_start_reference_pending", "运行时已返回，线程引用尚未持久确认")
		}
	}
	if err = w.Outcome(attempt, ref, startErr); err != nil {
		return b.Thread, nil, errs.Wrap(err, errs.UnknownOutcome, "agent_start_pending", "运行时启动结果未持久确认")
	}
	if startErr != nil {
		return b.Thread, nil, startErr
	}
	if err = m.watch(ctx, b.Thread, r); err != nil {
		return b.Thread, nil, errs.Wrap(err, errs.UnknownOutcome, "agent_observation_pending", "线程已启动，事件观察尚待恢复")
	}
	t, err := m.get(ctx, b.Thread, false)
	if err == nil {
		err = m.dispatch(ctx, t, first.Turn)
	}
	if err != nil {
		return b.Thread, nil, errs.Wrap(err, errs.UnknownOutcome, "agent_first_turn_pending", "首回合执行结果待核对，禁止自动重发")
	}
	w.Stage("await_complete", nil)
	done := make(chan struct{})
	m.completed[b.Thread] = done
	return b.Thread, done, nil
}

func contributionText(value any) string {
	if text, ok := value.(string); ok {
		return strings.TrimSpace(text)
	}
	data, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	var result struct {
		Brief string `json:"brief"`
		Text  string `json:"text"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return ""
	}
	if strings.TrimSpace(result.Brief) != "" {
		return strings.TrimSpace(result.Brief)
	}
	return strings.TrimSpace(result.Text)
}

func (m *Module) runtimeForThread(ctx context.Context, thread Thread) (runtime.Runtime, error) {
	if m.config.RuntimeForThread == nil {
		return m.runtime(ctx, thread.Instance)
	}
	binding, _, _, err := m.completionBinding(ctx, thread.ID)
	if err != nil {
		return nil, err
	}
	r, err := m.config.RuntimeForThread(ctx, binding)
	if err == nil && r == nil {
		err = errs.New(errs.Unavailable, "thread_runtime_unavailable", "可信解析器未返回原线程运行时")
	}
	return r, err
}

func (m *Module) notifyCompleted(thread string) {
	if done := m.completed[thread]; done != nil {
		close(done)
		delete(m.completed, thread)
	}
}
