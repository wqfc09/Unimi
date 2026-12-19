package app

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	envrole "github.com/wqfc09/unimi/core/contract/roles/agentenv"
	replicarole "github.com/wqfc09/unimi/core/contract/roles/replica"
	runtimerole "github.com/wqfc09/unimi/core/contract/roles/runtime"
	sandboxrole "github.com/wqfc09/unimi/core/contract/roles/sandbox"
	"github.com/wqfc09/unimi/core/core/work"
	agentplugin "github.com/wqfc09/unimi/plugins/agent"
	"github.com/wqfc09/unimi/plugins/filesystem-files"
	agentenv "github.com/wqfc09/unimi/plugins/runtime-agent-env"
	runtimet3 "github.com/wqfc09/unimi/plugins/runtime-t3"
	"github.com/wqfc09/unimi/plugins/sandbox"
)

// agentExecutionConfig 只由可信入口提供固定环境包及运行预算。
type agentExecutionConfig struct {
	Node, Instance, NodeBinary, Entry, Path string
	ReadOnly                                []string
	Limits                                  sandboxrole.Limits
}

type agentConnection struct {
	handle sandboxrole.Handle
	client *runtimet3.Client
}

type agentExecution struct {
	config   agentExecutionConfig
	checkout *files.CheckoutManager
	env      *agentenv.Module
	backend  *sandbox.LinuxBackend
	works    *work.Manager
	mu       sync.Mutex
	clients  map[string]agentConnection
	closed   bool
}

func newAgentExecution(cfg agentExecutionConfig, checkout *files.CheckoutManager, env *agentenv.Module, backend *sandbox.LinuxBackend, works *work.Manager) (*agentExecution, error) {
	if runtime.GOOS != "linux" {
		return nil, errs.New(errs.Precondition, "linux_agent_execution_required", "可信 Agent 执行装配仅支持已实现隔离的 Linux")
	}
	if cfg.Node == "" || cfg.Instance == "" || checkout == nil || env == nil || backend == nil || works == nil || len(cfg.ReadOnly) == 0 || cfg.Path == "" {
		return nil, errs.New(errs.InvalidInput, "agent_execution_configuration_required", "Agent 执行需要固定节点、实例、程序路径与全部可信组件")
	}
	for _, path := range append(append([]string{cfg.NodeBinary, cfg.Entry}, cfg.ReadOnly...), filepath.SplitList(cfg.Path)...) {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == string(filepath.Separator) {
			return nil, errs.New(errs.InvalidInput, "agent_package_path_invalid", "固定程序、PATH 与只读视图必须使用明确的规范绝对路径")
		}
		if _, err := os.Stat(path); err != nil {
			return nil, errs.Wrap(err, errs.Precondition, "agent_package_unavailable", "固定 Agent 环境包路径不可访问")
		}
	}
	cfg.ReadOnly = slices.Clone(cfg.ReadOnly)
	return &agentExecution{config: cfg, checkout: checkout, env: env, backend: backend, works: works, clients: map[string]agentConnection{}}, nil
}

func (a *agentExecution) PrepareThread(ctx context.Context, b *agentplugin.ThreadPreparation, w host.WorkHandle) (_ runtimerole.Runtime, _ runtimerole.ThreadSpec, resultErr error) {
	a.mu.Lock()
	closed := a.closed
	a.mu.Unlock()
	if closed {
		return nil, runtimerole.ThreadSpec{}, agentExecutionUnknown(nil, "Core 运行时装配连接已关闭")
	}
	computeNode, storageNode := b.ComputeNode, b.StorageNode
	if computeNode == "" {
		computeNode = b.Node
	}
	if storageNode == "" {
		storageNode = b.Node
	}
	remoteStorage := b.SourceNode != "" && b.TargetNode != "" && b.Revision != "" && b.SourceNode != b.TargetNode
	if remoteStorage && b.TargetNode != storageNode {
		return nil, runtimerole.ThreadSpec{}, errs.New(errs.Precondition, "agent_storage_target_mismatch", "线程 Storage 槽位与显式目标节点不一致")
	}
	// Compute 仍必须由当前可信 Runtime 执行；跨节点本阶段只接入
	// Storage 取件 seam，不伪造远端 Compute 或 SSH/VPS。
	if w == nil || b.StartWork != string(w.ID()) || b.Node != a.config.Node || b.Instance != a.config.Instance || computeNode != a.config.Node || storageNode != a.config.Node {
		return nil, runtimerole.ThreadSpec{}, errs.New(errs.Unavailable, "agent_preparation_binding_invalid", "线程准备需要当前节点的可信 Runtime 与 Storage")
	}
	original, err := a.works.Get(ctx, w.ID())
	if err != nil {
		return nil, runtimerole.ThreadSpec{}, err
	}
	if original.Workspace != b.Workspace || original.Plugin != "agent" || original.Name != "agent.thread.start" {
		return nil, runtimerole.ThreadSpec{}, agentExecutionUnknown(nil, "线程准备与原始 Start Work 归属不一致")
	}
	for _, attempt := range original.Attempts {
		if attempt.Kind == "agent.sandbox.create" {
			return nil, runtimerole.ThreadSpec{}, agentExecutionUnknown(nil, "原任务已有沙箱准备意图，禁止重新创建执行资源")
		}
	}
	request := files.CheckoutRequest{ID: b.Checkout, Workspace: b.Workspace, Snapshot: b.Snapshot, Requester: b.Thread}
	var handle sandboxrole.Handle
	composed := false
	checkoutUnknown := false
	defer func() {
		if resultErr == nil {
			return
		}
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		var cleanupErrors []error
		if handle.ID != "" {
			stopContext, stopCancel := context.WithTimeout(cleanup, 5*time.Second)
			cleanupErrors = append(cleanupErrors, a.stopTree(stopContext, handle))
			stopCancel()
		}
		if composed {
			cleanupErrors = append(cleanupErrors, a.env.Release(cleanup, b.Thread))
		}
		releaseCheckout := func() {
			if releaseErr := a.checkout.Release(cleanup, request); releaseErr != nil {
				failure := errs.Normalize(releaseErr)
				// Checkout may have failed before its durable claim. There is
				// then no row to release; preserve the original failure only.
				if failure == nil || failure.Reason != "checkout_not_found" {
					cleanupErrors = append(cleanupErrors, releaseErr)
				}
			}
		}
		switch {
		case checkoutUnknown:
			// 待对账的取件和副本保留给原 Work 核对。
		case b.Replica.ID != "":
			// Keep the checkout binding live until the Replica terminal state and
			// directory cleanup are confirmed. Releasing it first would orphan an
			// unknown/retained Replica and make a later retry impossible.
			if replicaErr := a.releaseReplica(cleanup, b.Replica, w); replicaErr != nil {
				cleanupErrors = append(cleanupErrors, replicaErr)
			} else {
				releaseCheckout()
			}
		default:
			releaseCheckout()
		}
		if err := errors.Join(cleanupErrors...); err != nil {
			resultErr = agentExecutionUnknown(errors.Join(resultErr, err), "准备失败，已知沙箱或临时权限回收尚未全部确认，保留 Handle 与副本对账")
		}
	}()
	if remoteStorage {
		// 目标 Storage 管理器沿用既有 provider 路径完成快照固定源版本校验、
		// 可信快照取件、checkout、Baseline 和 Replica lease 绑定。没有真实
		// SnapshotFetcher 时，这里明确返回 cross_node_snapshot_transfer_unavailable。
		_, receipt, prepareErr := a.checkout.PrepareReplicaOnStorage(ctx, files.ReplicaPreparationRequest{
			Workspace: b.Workspace, Snapshot: b.Snapshot, Revision: b.Revision,
			SourceNode: b.SourceNode, TargetNode: b.TargetNode, Owner: b.Thread, CheckoutID: b.Checkout,
		}, w)
		if receipt.ReplicaID != "" {
			b.Replica = agentplugin.ReplicaBinding{ID: receipt.ReplicaID, Baseline: receipt.BaselineID, Owner: receipt.Owner, Lease: receipt.LeaseID, State: receipt.State}
		}
		if prepareErr != nil {
			checkoutUnknown = receipt.State == "unknown" || preserveCheckoutAfterReplicaFailure(prepareErr)
			return nil, runtimerole.ThreadSpec{}, prepareErr
		}
	} else {
		if _, err := a.checkout.Checkout(ctx, request, w); err != nil {
			failure := errs.Normalize(err)
			checkoutUnknown = failure != nil && failure.Code == errs.UnknownOutcome
			return nil, runtimerole.ThreadSpec{}, err
		}
		if binding, bindingErr := a.checkout.ReplicaBindingForCheckout(ctx, b.Checkout); bindingErr != nil {
			if failure := errs.Normalize(bindingErr); failure != nil && (failure.Reason == "replica_snapshot_unverified" || failure.Reason == "replica_in_progress") {
				// 保留待核验或由另一个操作处理的副本及取件绑定。
				checkoutUnknown = true
			} else if cleanupBinding, ok := replicaCleanupBinding(binding, b.Thread); ok {
				// Preserve an opaque binding even when lease/Core verification fails;
				// the defer must not release the checkout and orphan this Replica.
				b.Replica = cleanupBinding
				checkoutUnknown = preserveCheckoutAfterReplicaFailure(bindingErr)
			} else if binding.ReplicaID != "" && binding.Owner != b.Thread {
				// A partial binding owned by another thread is evidence of an
				// authorization boundary, not a cleanup capability. Keep it out of
				// releaseReplica so this failure cannot discard another owner's copy.
				checkoutUnknown = true
			}
			return nil, runtimerole.ThreadSpec{}, bindingErr
		} else if binding.ReplicaID != "" {
			if binding.Owner != b.Thread {
				return nil, runtimerole.ThreadSpec{}, errs.New(errs.PermissionDenied, "agent_replica_owner_required", "线程不能绑定其他 owner 的 Replica")
			}
			b.Replica = agentplugin.ReplicaBinding{ID: binding.ReplicaID, Baseline: binding.BaselineID, Owner: binding.Owner, Lease: binding.LeaseID}
		} else {
			_, receipt, prepareErr := a.checkout.PrepareReplica(ctx, b.Workspace, b.Snapshot, b.Thread, b.Checkout, w)
			if receipt.ReplicaID != "" {
				b.Replica = agentplugin.ReplicaBinding{ID: receipt.ReplicaID, Baseline: receipt.BaselineID, Owner: receipt.Owner, Lease: receipt.LeaseID, State: receipt.State}
			}
			if prepareErr != nil {
				checkoutUnknown = receipt.State == "unknown" || preserveCheckoutAfterReplicaFailure(prepareErr)
				return nil, runtimerole.ThreadSpec{}, prepareErr
			}
		}
	}
	if b.Replica.ID == "" || b.Replica.Owner != b.Thread || b.Replica.Lease == "" {
		return nil, runtimerole.ThreadSpec{}, errs.New(errs.UnknownOutcome, "agent_replica_binding_invalid", "Storage 准备未返回完整的可信 Replica lease")
	}
	attempt, err := w.Intent("agent.env.compose", b)
	if err != nil {
		return nil, runtimerole.ThreadSpec{}, err
	}
	// Compose 可能在报错前已签发部分权限，失败路径也必须调用 Release。
	composed = true
	environment, composeErr := a.env.Compose(ctx, envrole.ComposeRequest{Run: b.Thread, Identity: b.Identity, Node: b.Node, Driver: "pi", Route: b.Model, Workspaces: []string{b.Workspace}})
	if err := w.Outcome(attempt, map[string]string{"run": b.Thread, "env_version": environment.EnvVersion, "hash": environment.Hash}, composeErr); err != nil {
		return nil, runtimerole.ThreadSpec{}, agentExecutionUnknown(err, "环境准备结果未持久确认")
	}
	if composeErr != nil {
		return nil, runtimerole.ThreadSpec{}, composeErr
	}
	workdir, err := a.checkout.ReplicaWorkdir(ctx, b.Replica.ID, b.Replica.Owner, b.Replica.Baseline)
	if err != nil {
		return nil, runtimerole.ThreadSpec{}, err
	}
	spec, err := a.env.RuntimeSpec(ctx, b.Thread, workdir, b.Mode)
	if err != nil {
		return nil, runtimerole.ThreadSpec{}, err
	}
	view, launchEnv, err := a.launchView(workdir, environment)
	if err != nil {
		return nil, runtimerole.ThreadSpec{}, err
	}
	network, err := agentNetwork(spec)
	if err != nil {
		return nil, runtimerole.ThreadSpec{}, err
	}
	attempt, err = w.Intent("agent.sandbox.create", b)
	if err != nil {
		return nil, runtimerole.ThreadSpec{}, err
	}
	handle, err = a.backend.Create(ctx, sandboxrole.Spec{View: view, Network: network, Limits: a.config.Limits})
	if err != nil && handle.ID != "" {
		err = agentExecutionUnknown(err, "监督器创建返回 Handle，但结果尚未确认")
	}
	if outcomeErr := w.Outcome(attempt, handle, err); outcomeErr != nil {
		return nil, runtimerole.ThreadSpec{}, agentExecutionUnknown(outcomeErr, "监督器 Handle 未持久确认，禁止重新创建")
	}
	if err != nil {
		return nil, runtimerole.ThreadSpec{}, err
	}
	attempt, err = w.Intent("agent.sandbox.start", b)
	if err != nil {
		return nil, runtimerole.ThreadSpec{}, err
	}
	process, startErr := a.backend.Start(ctx, handle, []string{a.config.NodeBinary, a.config.Entry}, launchEnv)
	if err := w.Outcome(attempt, process, startErr); err != nil {
		return nil, runtimerole.ThreadSpec{}, agentExecutionUnknown(err, "沙箱启动结果未持久确认")
	}
	if startErr != nil {
		return nil, runtimerole.ThreadSpec{}, startErr
	}
	client, err := a.connect(ctx, b.Thread, handle, b.Mode)
	if err != nil {
		return nil, runtimerole.ThreadSpec{}, err
	}
	return client, spec, nil
}

func preserveCheckoutAfterReplicaFailure(err error) bool {
	failure := errs.Normalize(err)
	if failure == nil {
		return false
	}
	switch failure.Reason {
	case "replica_in_progress", "checkout_replica_binding_changed", "replica_snapshot_unverified":
		return true
	default:
		return failure.Code == errs.UnknownOutcome
	}
}

func replicaCleanupBinding(binding files.ReplicaBinding, owner string) (agentplugin.ReplicaBinding, bool) {
	if binding.ReplicaID == "" || owner == "" || binding.Owner != owner {
		return agentplugin.ReplicaBinding{}, false
	}
	return agentplugin.ReplicaBinding{ID: binding.ReplicaID, Baseline: binding.BaselineID, Owner: binding.Owner, Lease: binding.LeaseID}, true
}

func (a *agentExecution) launchView(workdir string, env envrole.EnvSpec) (sandboxrole.View, map[string]string, error) {
	if !filepath.IsAbs(env.Home) || filepath.Clean(env.Home) != env.Home || env.Home == string(filepath.Separator) {
		return sandboxrole.View{}, nil, errs.New(errs.Precondition, "agent_environment_home_missing", "环境缺少规范的线程私有 Home")
	}
	if len(env.Paths) == 0 {
		return sandboxrole.View{}, nil, errs.New(errs.Precondition, "agent_environment_paths_missing", "环境没有声明线程所需目录")
	}
	readOnly := slices.Clone(a.config.ReadOnly)
	readWrite := []string{workdir}
	seenReadOnly := make(map[string]struct{}, len(readOnly))
	seenReadWrite := make(map[string]struct{}, len(readWrite))
	for _, path := range readOnly {
		seenReadOnly[path] = struct{}{}
	}
	for _, path := range readWrite {
		seenReadWrite[path] = struct{}{}
	}
	for _, declared := range env.Paths {
		path := declared.Path
		if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == string(filepath.Separator) {
			return sandboxrole.View{}, nil, errs.New(errs.Precondition, "agent_environment_path_invalid", "环境声明了无效目录")
		}
		if _, err := os.Stat(path); err != nil {
			return sandboxrole.View{}, nil, errs.Wrap(err, errs.Precondition, "agent_environment_path_unavailable", "环境声明的目录不可访问")
		}
		switch declared.Mode {
		case envrole.PathReadOnly:
			if _, ok := seenReadWrite[path]; ok {
				return sandboxrole.View{}, nil, errs.New(errs.Precondition, "agent_environment_path_conflict", "目录同时声明为只读和可写")
			}
			if _, ok := seenReadOnly[path]; !ok {
				readOnly = append(readOnly, path)
				seenReadOnly[path] = struct{}{}
			}
		case envrole.PathReadWrite:
			if _, ok := seenReadOnly[path]; ok {
				return sandboxrole.View{}, nil, errs.New(errs.Precondition, "agent_environment_path_conflict", "目录同时声明为只读和可写")
			}
			if _, ok := seenReadWrite[path]; !ok {
				readWrite = append(readWrite, path)
				seenReadWrite[path] = struct{}{}
			}
		default:
			return sandboxrole.View{}, nil, errs.New(errs.Precondition, "agent_environment_path_mode_invalid", "环境声明了未知目录权限模式")
		}
	}
	if _, ok := seenReadWrite[env.Home]; !ok {
		return sandboxrole.View{}, nil, errs.New(errs.Precondition, "agent_environment_home_unmounted", "线程私有 Home 必须声明为可写目录")
	}
	launch := make(map[string]string, len(env.Driver.Env)+len(env.Env)+4)
	for key, value := range env.Env {
		launch[key] = value
	}
	for key, value := range env.Driver.Env {
		launch[key] = value
	}
	launch["HOME"], launch["PATH"] = env.Home, a.config.Path
	if os.Getenv("UNIMI_T3_DIAGNOSTICS") == "1" {
		launch["T3_DIAGNOSTICS"] = "1"
	}
	return sandboxrole.View{ReadOnly: readOnly, ReadWrite: readWrite, Workdir: workdir}, launch, nil
}

func agentNetwork(spec runtimerole.ThreadSpec) (sandboxrole.NetSpec, error) {
	network := sandboxrole.NetSpec{Policy: "public_no_lan"}
	urls := []string{spec.Model.BaseURL}
	for _, server := range spec.MCP {
		urls = append(urls, server.URL)
	}
	for _, address := range urls {
		parsed, err := url.Parse(address)
		if err != nil || parsed.Hostname() == "" || parsed.User != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			return sandboxrole.NetSpec{}, errs.New(errs.Precondition, "agent_endpoint_invalid", "模型与 MCP 必须使用已签发的 HTTP(S) 地址")
		}
		host := parsed.Hostname()
		if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return sandboxrole.NetSpec{}, errs.New(errs.Precondition, "agent_endpoint_not_loopback", "Agent 临时模型与 MCP 必须绑定本机 loopback 地址")
		}
		port := parsed.Port()
		if port == "" {
			port = "80"
			if parsed.Scheme == "https" {
				port = "443"
			}
		}
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return sandboxrole.NetSpec{}, errs.New(errs.Precondition, "agent_endpoint_port_invalid", "模型与 MCP 端口无效")
		}
		authority := net.JoinHostPort(parsed.Hostname(), port)
		if !slices.Contains(network.Allow, authority) {
			network.Allow = append(network.Allow, authority)
		}
	}
	return network, nil
}

func (a *agentExecution) load(ctx context.Context, b agentplugin.CompletionBinding) (agentplugin.ThreadPreparation, sandboxrole.Handle, error) {
	if b.Node != a.config.Node || b.Instance != a.config.Instance || b.StartWork == "" {
		return agentplugin.ThreadPreparation{}, sandboxrole.Handle{}, agentExecutionUnknown(nil, "线程没有匹配的固定节点、实例或原始 Work")
	}
	record, err := a.works.Get(ctx, ids.WorkID(b.StartWork))
	if err != nil {
		return agentplugin.ThreadPreparation{}, sandboxrole.Handle{}, err
	}
	return agentSandboxReceipt(record, b)
}

func agentSandboxReceipt(record host.WorkRecord, b agentplugin.CompletionBinding) (agentplugin.ThreadPreparation, sandboxrole.Handle, error) {
	var preparation agentplugin.ThreadPreparation
	var handle sandboxrole.Handle
	if string(record.ID) != b.StartWork || record.Plugin != "agent" || record.Name != "agent.thread.start" || record.Workspace != b.Workspace {
		return preparation, handle, agentExecutionUnknown(nil, "原始 Start Work 归属不一致")
	}
	found := false
	for _, attempt := range record.Attempts {
		if attempt.Kind != "agent.sandbox.create" {
			continue
		}
		var intent agentplugin.ThreadPreparation
		var result struct {
			Op    ids.OpID           `json:"op"`
			Data  sandboxrole.Handle `json:"data"`
			Error *errs.Error        `json:"error"`
		}
		if found || attempt.Work != record.ID || json.Unmarshal(attempt.Intent, &intent) != nil {
			return preparation, handle, agentExecutionUnknown(nil, "沙箱 Handle 缺少唯一、匹配且持久成功的原始回执")
		}
		replicaMatches := intent.Replica == b.Replica || intent.Replica.ID == "" || b.Replica.ID == ""
		if !replicaMatches || intent.Thread != b.Thread || intent.Checkout != b.Checkout || intent.Sandbox != b.Sandbox || intent.Workspace != b.Workspace || intent.Identity != b.Identity || intent.Node != b.Node || intent.Instance != b.Instance || intent.CreatorRef != b.CreatorRef || intent.StartWork != b.StartWork || intent.Snapshot == "" || attempt.State != "succeeded" || json.Unmarshal(attempt.Result, &result) != nil || result.Op != record.Op || result.Error != nil || result.Data.ID == "" || result.Data.PID <= 0 || !filepath.IsAbs(result.Data.Socket) {
			return preparation, handle, agentExecutionUnknown(nil, "沙箱 Handle 缺少唯一、匹配且持久成功的原始回执")
		}
		found, preparation, handle = true, intent, result.Data
	}
	if !found {
		return preparation, handle, agentExecutionUnknown(nil, "原始 Start Work 没有已确认的沙箱 Handle")
	}
	return preparation, handle, nil
}

func (a *agentExecution) RuntimeForThread(ctx context.Context, b agentplugin.CompletionBinding) (runtimerole.Runtime, error) {
	preparation, handle, err := a.load(ctx, b)
	if err != nil {
		return nil, err
	}
	return a.connect(ctx, b.Thread, handle, preparation.Mode)
}

func (a *agentExecution) connect(ctx context.Context, thread string, handle sandboxrole.Handle, mode string) (*runtimet3.Client, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return nil, agentExecutionUnknown(nil, "Core 运行时装配连接已关闭")
	}
	if cached, ok := a.clients[thread]; ok {
		if cached.handle != handle {
			return nil, agentExecutionUnknown(nil, "内存连接与持久沙箱 Handle 不一致")
		}
		if status, err := cached.client.Probe(ctx); err == nil && status.Ready {
			return cached.client, nil
		}
		_ = cached.client.Close()
		delete(a.clients, thread)
	}
	for {
		observed, err := a.backend.Inspect(ctx, handle)
		if err != nil || !observed.Alive {
			return nil, agentExecutionUnknown(err, "沙箱进程树不可确认存活，禁止重新启动")
		}
		access, err := sandbox.LinuxRuntimeAccess(ctx, handle)
		if err != nil {
			return nil, agentExecutionUnknown(err, "原监督器运行时端点不可确认")
		}
		if access.State.WorkerReady {
			conn, err := (&net.Dialer{}).DialContext(ctx, "unix", access.CoreSocket)
			if err != nil {
				return nil, agentExecutionUnknown(err, "原运行时连接不可访问")
			}
			client, err := runtimet3.New(ctx, conn, access.Token)
			if err != nil {
				return nil, agentExecutionUnknown(err, "原运行时握手未确认")
			}
			status, err := client.Probe(ctx)
			if err != nil || !status.Ready || !slices.Contains(client.Info().Caps.Approvals.NativeModes, mode) {
				_ = client.Close()
				return nil, agentExecutionUnknown(err, "运行时尚未就绪或没有原生支持所选权限模式")
			}
			a.clients[thread] = agentConnection{handle: handle, client: client}
			return client, nil
		}
		select {
		case <-ctx.Done():
			return nil, agentExecutionUnknown(ctx.Err(), "等待原运行时 worker 就绪超时，禁止重复启动")
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (a *agentExecution) CompletionCleanup(ctx context.Context, b agentplugin.CompletionBinding, w host.WorkHandle) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if w == nil {
		return errs.New(errs.Precondition, "completion_work_required", "执行资源释放需要当前 Complete Work")
	}
	preparation, handle, err := a.load(ctx, b)
	if err != nil {
		return err
	}
	if b.Replica.ID == "" {
		b.Replica = preparation.Replica
	}
	observed, err := a.backend.Inspect(ctx, handle)
	if err != nil {
		return agentExecutionUnknown(err, "无法确认原沙箱进程树状态，保留收尾中")
	}
	stopped := !observed.Alive && len(observed.Processes) == 0
	if !stopped && b.Runtime != (runtimerole.ThreadRef{}) {
		r, err := a.RuntimeForThread(ctx, b)
		if err != nil {
			return err
		}
		if err := agentExecutionStep(w, "agent.runtime.end", b, func() error {
			return endAgentRuntime(ctx, r, b.Runtime)
		}); err != nil {
			return err
		}
	}
	for _, step := range []struct {
		kind string
		run  func() error
	}{
		{"agent.sandbox.stop", func() error { return a.stopTree(ctx, handle) }},
		{"agent.env.release", func() error { return a.env.Release(ctx, b.Thread) }},
		{"agent.checkout.release", func() error {
			return a.checkout.Release(ctx, files.CheckoutRequest{ID: b.Checkout, Workspace: b.Workspace, Snapshot: preparation.Snapshot, Requester: b.Thread})
		}},
		{"agent.sandbox.close", func() error { return a.backend.CloseHandle(ctx, handle) }},
	} {
		if step.kind == "agent.checkout.release" {
			if err := a.releaseReplica(ctx, b.Replica, w); err != nil {
				return err
			}
		}
		if err := agentExecutionStep(w, step.kind, b, step.run); err != nil {
			return err
		}
	}
	a.mu.Lock()
	if cached, ok := a.clients[b.Thread]; ok {
		_ = cached.client.Close()
		delete(a.clients, b.Thread)
	}
	a.mu.Unlock()
	return nil
}

func (a *agentExecution) releaseReplica(ctx context.Context, binding agentplugin.ReplicaBinding, w host.WorkHandle) error {
	if binding.ID == "" {
		return nil
	}
	if a.checkout == nil {
		return errs.New(errs.Precondition, "replica_cleanup_unavailable", "Replica 生命周期清理缺少可信 provider")
	}
	var attempt host.AttemptID
	if w != nil {
		var err error
		attempt, err = w.Intent("filesystem.replica.release", binding)
		if err != nil {
			return err
		}
	}
	provider := a.checkout.Materializer()
	hasCandidate, candidateErr := a.checkout.ReplicaHasCandidate(ctx, binding.ID, binding.Owner)
	var receipt replicarole.ReleaseReceipt
	releaseErr := candidateErr
	if err := a.checkout.VerifyReplicaState(ctx, binding.ID, binding.Owner, binding.Baseline, "materialized"); err != nil {
		// A previously completed release is handled idempotently below; any
		// other mirror split must remain unknown instead of trusting provider state.
		if inspector, ok := provider.(replicarole.Inspector); !ok {
			releaseErr = err
		} else if state, inspectErr := inspector.Inspect(ctx, replicarole.InspectInput{ReplicaID: binding.ID, Owner: binding.Owner}); inspectErr != nil || state.State != "released" && state.State != "retained" {
			releaseErr = err
		}
	}
	if inspector, ok := provider.(replicarole.Inspector); ok {
		if releaseErr != nil {
			if w != nil {
				if outcomeErr := w.Outcome(attempt, receipt, releaseErr); outcomeErr != nil {
					return agentExecutionUnknown(outcomeErr, "Replica 生命周期释放结果未持久确认")
				}
			}
			return releaseErr
		}
		state, inspectErr := inspector.Inspect(ctx, replicarole.InspectInput{ReplicaID: binding.ID, Owner: binding.Owner})
		if inspectErr != nil {
			releaseErr = inspectErr
		} else if state.State == "materialized" && state.Dirty {
			// Completion cannot silently retain an unsubmitted Agent change:
			// submitReplica only accepts materialized state, so retaining here
			// would strand the dirty directory outside the candidate flow.
			releaseErr = errs.New(errs.Conflict, "replica_dirty", "Agent Replica 存在未提交改动，必须先提交候选或显式对账")
		} else if state.State == "released" {
			receipt = replicarole.ReleaseReceipt{ReplicaID: binding.ID, State: "released"}
		} else {
			disposition := "discard"
			if hasCandidate {
				disposition = "retain"
			}
			// The lifecycle wrapper owns the single Work attempt. Provider calls
			// must not create a nested intent for the same release.
			receipt, releaseErr = provider.Release(ctx, replicarole.ReleaseInput{ReplicaID: binding.ID, Owner: binding.Owner, Disposition: disposition, ExpectedBaseline: binding.Baseline})
		}
	} else if releaseErr == nil {
		disposition := "discard"
		if hasCandidate {
			disposition = "retain"
		}
		receipt, releaseErr = provider.Release(ctx, replicarole.ReleaseInput{ReplicaID: binding.ID, Owner: binding.Owner, Disposition: disposition, ExpectedBaseline: binding.Baseline})
	}
	if releaseErr == nil {
		expected := "retained"
		if receipt.State == "released" {
			expected = "released"
		}
		releaseErr = a.checkout.VerifyReplicaState(ctx, binding.ID, binding.Owner, binding.Baseline, expected)
	}
	if releaseErr == nil && receipt.State == "released" && !hasCandidate {
		if cleaner, ok := provider.(replicarole.Cleaner); ok {
			releaseErr = cleaner.Cleanup(ctx, replicarole.CleanupInput{ReplicaID: binding.ID, Owner: binding.Owner})
		}
	}
	if w != nil {
		if outcomeErr := w.Outcome(attempt, receipt, releaseErr); outcomeErr != nil {
			return agentExecutionUnknown(outcomeErr, "Replica 生命周期释放结果未持久确认")
		}
	}
	return releaseErr
}

// RecoverReplica finalizes a claimed Replica when startup stopped before a
// runtime/sandbox reference was persisted. The original Work handle is gone
// after process restart, so releaseReplica performs the same Core/provider
// checks without creating a second in-memory Work attempt.
func (a *agentExecution) RecoverReplica(ctx context.Context, binding agentplugin.CompletionBinding) error {
	if binding.Replica.ID == "" {
		return nil
	}
	if err := a.releaseReplica(ctx, binding.Replica, nil); err != nil {
		return err
	}
	if binding.Checkout != "" {
		if err := a.checkout.ReleaseBoundCheckout(ctx, binding.Checkout, binding.Workspace, binding.Thread); err != nil {
			return err
		}
	}
	return nil
}

func endAgentRuntime(ctx context.Context, r runtimerole.Runtime, ref runtimerole.ThreadRef) error {
	observed, err := r.Inspect(ctx, ref)
	if err != nil {
		return err
	}
	if observed.Turn != nil {
		if err := r.InterruptTurn(ctx, *observed.Turn); err != nil {
			return err
		}
		for observed.Turn != nil {
			select {
			case <-ctx.Done():
				return agentExecutionUnknown(ctx.Err(), "原回合中断后尚未确认终态")
			case <-time.After(50 * time.Millisecond):
			}
			observed, err = r.Inspect(ctx, ref)
			if err != nil {
				return err
			}
		}
	}
	if err := r.EndThread(ctx, ref); err != nil {
		return err
	}
	observed, err = r.Inspect(ctx, ref)
	if err != nil || observed.Alive || observed.Turn != nil || observed.BackgroundPending || observed.State != "ended" {
		return agentExecutionUnknown(err, "原运行时会话结束尚未确认")
	}
	return nil
}

func (a *agentExecution) stopTree(ctx context.Context, handle sandboxrole.Handle) error {
	if err := a.backend.Stop(ctx, handle, 3*time.Second); err != nil {
		return err
	}
	observed, err := a.backend.Inspect(ctx, handle)
	if err != nil || observed.Alive || len(observed.Processes) != 0 {
		return agentExecutionUnknown(err, "沙箱整棵进程树尚未确认停止")
	}
	return nil
}

func agentExecutionStep(w host.WorkHandle, kind string, binding agentplugin.CompletionBinding, run func() error) error {
	attempt, err := w.Intent(kind, binding)
	if err != nil {
		return err
	}
	err = run()
	if err != nil {
		err = agentExecutionUnknown(err, "执行资源释放步骤尚未确认")
	}
	if outcomeErr := w.Outcome(attempt, map[string]bool{"confirmed": err == nil}, err); outcomeErr != nil {
		return agentExecutionUnknown(outcomeErr, "执行资源释放回执未持久确认")
	}
	return err
}

// Close 仅断开 Core 客户端；Agent、supervisor、Session 和副本继续保留。
func (a *agentExecution) Close(context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.closed = true
	for thread, cached := range a.clients {
		_ = cached.client.Close()
		delete(a.clients, thread)
	}
	return nil
}

func agentExecutionUnknown(cause error, message string) error {
	err := errs.Wrap(cause, errs.UnknownOutcome, "agent_execution_unconfirmed", message)
	err.SideEffect = errs.SideEffectPossible
	return err
}
