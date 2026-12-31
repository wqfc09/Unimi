// Package app 组装当前已验证的本机运行组件，Unix socket 只允许本机用户访问。
package app

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	replicaRole "github.com/wqfc09/unimi/core/contract/roles/replica"
	snapshotrole "github.com/wqfc09/unimi/core/contract/roles/snapshot"
	"github.com/wqfc09/unimi/core/contract/roles/source"
	"github.com/wqfc09/unimi/core/core/artifact"
	"github.com/wqfc09/unimi/core/core/authz"
	coreNodekey "github.com/wqfc09/unimi/core/core/authz/nodekey"
	"github.com/wqfc09/unimi/core/core/config"
	"github.com/wqfc09/unimi/core/core/dispatch"
	"github.com/wqfc09/unimi/core/core/face"
	"github.com/wqfc09/unimi/core/core/feed"
	"github.com/wqfc09/unimi/core/core/framing/httpjson"
	"github.com/wqfc09/unimi/core/core/janitor"
	"github.com/wqfc09/unimi/core/core/obs"
	"github.com/wqfc09/unimi/core/core/registry"
	"github.com/wqfc09/unimi/core/core/resource"
	"github.com/wqfc09/unimi/core/core/resource/peer"
	"github.com/wqfc09/unimi/core/core/store"
	coresync "github.com/wqfc09/unimi/core/core/sync"
	"github.com/wqfc09/unimi/core/core/work"
	"github.com/wqfc09/unimi/plugins/collaboration-collab"
	"github.com/wqfc09/unimi/plugins/development"
	"github.com/wqfc09/unimi/plugins/filesystem-files"
	"github.com/wqfc09/unimi/plugins/identity-keynode"
	"github.com/wqfc09/unimi/plugins/oauth"
	"github.com/wqfc09/unimi/plugins/runtime-agent-env/cloud"
)

// SocketPath 是仅供本机客户端使用的私有Unix入口。
func SocketPath(home string) string { return filepath.Join(home, "run", "unimi.sock") }

// Serve 在明确指定的 Home 中运行本机服务，demo 启用阶段 A 的测试插件。
func Serve(ctx context.Context, home, node, workspace string, demo bool) error {
	return ServeWithOptions(ctx, home, node, workspace, demo, ServeOptions{})
}

// ServeWithOptions 仅在显式设置时开放本机TLS配对与节点通道。
func ServeWithOptions(ctx context.Context, home, node, workspace string, demo bool, options ServeOptions) error {
	return serveWithStorage(ctx, home, node, workspace, demo, options, nil)
}

type storageRuntime struct {
	checkout *files.CheckoutManager
	reader   host.ResourceReader
	manager  *work.Manager
	drive    *driveHost
	wire     *snapshotWire
}

func serveWithStorage(ctx context.Context, home, node, workspace string, demo bool, options ServeOptions, bind func(storageRuntime)) (retErr error) {
	if home == "" {
		return errs.New(errs.InvalidInput, "home_required", "开发服务必须显式指定Home")
	}
	configPath := filepath.Join(home, "config.toml")
	var startup *config.Candidate
	bootstrap := config.Bootstrap{Node: config.Node{ID: node, Profile: "minimal", Listen: "unix"}, Retention: config.DefaultRetention()}
	candidate, loadErr := config.Load(configPath)
	if loadErr == nil {
		if node != "" && node != candidate.Values().Node.ID {
			return errs.New(errs.InvalidInput, "node_config_conflict", "命令行节点与配置文件不一致")
		}
		bootstrap = candidate.Values()
		startup = &candidate
	} else if !errors.Is(loadErr, os.ErrNotExist) {
		return loadErr
	}
	if bootstrap.Node.ID == "" {
		existing, found, err := config.StoredIdentity(ctx, filepath.Join(home, "state", "unimi.db"))
		if err != nil {
			return err
		}
		if found {
			bootstrap.Node.ID = existing
		} else {
			bootstrap.Node.ID = "node_local"
		}
	}
	node = bootstrap.Node.ID
	kind, _, err := ids.Parse(node)
	if err != nil || kind != ids.KindNode {
		return errs.New(errs.InvalidInput, "invalid_node", "节点必须使用合法node_标识")
	}
	if err := validatePeerRoutes(node, options.PeerRoutes); err != nil {
		return err
	}
	if err := validatePeerRouteCandidates(node, options.PeerRouteCandidates); err != nil {
		return err
	}
	if err := validateMCPListen(options.MCPListen); err != nil {
		return err
	}
	if err := validateMCPListen(options.ClientListen); err != nil {
		return err
	}
	if err := validatePeerListen(options.PeerListen); err != nil {
		return err
	}
	for _, id := range selectedPluginIDs(bootstrap, workspace, demo) {
		if id != "files" && id != "exec" {
			continue
		}
		inside, err := keynodeDirectoryWithinWorkspace(home, workspace)
		if err != nil {
			return errs.Wrap(err, errs.InvalidInput, "home_visibility_unresolved", "无法核对Home与项目文件视图")
		}
		if inside {
			return errs.New(errs.InvalidInput, "home_in_project_view", "Home含节点身份与私有状态，必须位于项目文件视图之外")
		}
		break
	}
	if err := os.MkdirAll(filepath.Join(home, "run"), 0700); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(home, "run", "daemon.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, lock.Close()) }()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("another process owns this Home: %w", err)
	}
	// 0097：全部监听经 face 注册表；管理面是固定 Unix socket，Accept 时核对对端 uid。
	faces := face.NewRegistry()
	adminMux, peerMux, clientMux := face.NewMux(face.Admin), face.NewMux(face.Peer), face.NewMux(face.Client)
	listener, err := faces.ListenUnix(ctx, face.Admin, SocketPath(home), "core", face.HTTPJSON)
	if err != nil {
		return err
	}
	defer listener.Close()
	state, err := store.Open(ctx, filepath.Join(home, "state", "unimi.db"), node)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, state.Close()) }()
	localSync, err := coresync.New(state.DB(), node)
	if err != nil {
		return err
	}
	peerManifest, err := coresync.NewPeerManifest(state, node)
	if err != nil {
		return err
	}
	log, err := obs.OpenLog(filepath.Join(home, "logs"), nil)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, log.Close()) }()
	validate := func(values config.Values) error { return validatePlugins(values, workspace) }
	configuration, err := config.New(ctx, state, bootstrap, func(snapshot config.Snapshot) {
		log.SetRetention(snapshot.Retention.LogInfo, snapshot.Retention.LogWarn, snapshot.Retention.LogError)
	}, validate)
	if err != nil {
		return err
	}
	if configuration.Snapshot().Node.ID != node {
		return errs.New(errs.Precondition, "node_identity_conflict", "该Home属于不同节点，请使用原节点配置或新的Home")
	}
	if startup != nil {
		if _, err := configuration.ActivateStartup(ctx, *startup); err != nil {
			return err
		}
	}
	if err := validate(configuration.Snapshot().Values); err != nil {
		return err
	}
	if err := pendingJoin(ctx, state, home); err != nil {
		return err
	}
	authenticator, err := NewLocalAuthenticator(ctx, state, node)
	if err != nil {
		return err
	}
	if err := log.Prune(time.Now().UTC()); err != nil {
		return err
	}
	record := obs.New(state.DB(), log.Logger())
	manager := work.New(state)
	delegations := authz.NewDelegations(state, node)
	tokens := authz.NewTokens(state, node)
	scopedPolicy := authz.NewScopedPolicy(tokens, delegations)
	snapshot := configuration.Snapshot()
	policy := apiKeyExecutionPolicy{base: scopedPolicy, checkAgent: agentRunCheck(state, node)}
	if raw := snapshot.Plugin[development.ID]; raw != nil {
		var dev development.Config
		if err := json.Unmarshal(raw, &dev); err != nil {
			return err
		}
		policy.developmentClient = dev.Client
	}
	dispatcher := dispatch.New(state.DB(), record, node, &policy)
	dispatcher.BindWork(manager)
	dispatcher.BindConfigVersion(configuration.Version)
	sessions := authz.NewSessions(state, node)

	listen := effectiveListen(snapshot.Listen, options)
	if len(snapshot.MCPClients) == 0 {
		if err := oauth.DisablePersistentClients(ctx, checkoutStore{state: state}); err != nil {
			return err
		}
	}
	var mcpAddress string
	if listen.Client == "" && slices.Contains(selectedPluginIDs(snapshot.Values, workspace, demo), "agent") {
		return errs.New(errs.Precondition, "agent_mcp_listener_required", "Agent执行需要客户端面提供MCP：在[listen]中设置client，或用--client-listen临时覆盖")
	}
	modules, err := buildPlugins(ctx, snapshot.Values, home, node, workspace, state, demo, sessions, agentApplicationServices{tokens: tokens, works: manager, mcpAddress: func() string { return mcpAddress }})
	if err != nil {
		return err
	}
	runtimeCloud := cloudRuntime{home: home, manager: manager, version: configuration.Version}
	var localSource source.Source
	var sourceRoot string
	for _, module := range modules {
		if m, ok := module.(*cloud.Module); ok {
			policy.cloud = m
			if slices.ContainsFunc(m.Config.Bindings, func(b cloud.Binding) bool { return b.AllowLinks }) {
				if !strings.HasPrefix(listen.PublicURL, "https://") || listen.Client == "" {
					return errs.New(errs.InvalidInput, "cloud_public_url_required", "图片链接需要启用客户端面并配置 HTTPS public_url")
				}
				runtimeCloud.desktops.images = artifact.New()
				runtimeCloud.desktops.publicURL = strings.TrimSuffix(listen.PublicURL, "/")
			}
			m.Execute = runtimeCloud.execute
			m.Admin = cloudAdmin{m, dispatcher, manager, state.DB()}.handle
			modules = append(modules, cloudModules(m, manager, configuration.Version)...)
		}
		if fileModule, ok := module.(*files.Module); ok {
			localSource = fileModule
			sourceRoot = workspace
		}
	}
	resources, err := resource.New(ctx, state, home, node, configuration.Snapshot().Node.Profile, sourceRoot, localSource)
	if err != nil {
		for i := len(modules) - 1; i >= 0; i-- {
			err = errors.Join(err, modules[i].Close(ctx))
		}
		return err
	}
	localReader := resource.NewReader(resources, scopedPolicy)
	resourceReader := &snapshotReader{ResourceReader: localReader}
	// 所有取件管理器共用已选择的快照位置和节点通道。
	checkouts := make([]*files.CheckoutManager, 0)
	reg := registry.New(state, dispatcher, registry.Options{RoleProviders: snapshot.Roles, Config: snapshot.Plugin, Resources: resourceReader, Leases: manager})
	// 资源清理独立于请求排空预算，也覆盖启动中途失败和Serve异常。
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
		open, err := manager.Open(cleanup)
		retErr = errors.Join(retErr, err)
		for _, task := range open {
			// 节点通道关闭已通知 SSH 观察者退出，等它记下待核对的原尝试。
			if task.Stage == "env.ssh" && task.State == string(work.Running) {
				continue
			}
			if task.State != string(work.Unknown) {
				retErr = errors.Join(retErr, manager.RequestCancel(cleanup, task.ID))
			}
		}
		for _, task := range open {
			if task.State != string(work.Unknown) {
				_, err := manager.Wait(cleanup, task.ID)
				retErr = errors.Join(retErr, err)
			}
		}
		stop()
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer closeCancel()
		retErr = errors.Join(retErr, reg.Close(closeCtx))
	}()

	if err := reg.Load(ctx, modules...); err != nil {
		return err
	}
	for _, module := range modules {
		if application, ok := module.(*agentApplication); ok && application.checkout != nil {
			checkouts = append(checkouts, application.checkout)
			application.checkout.BindSourceRevision(resources.SourceRevision)
			resources.BindReplicaMaterializer(application.checkout.Materializer())
		}
	}
	prepare := newScopePreparer(state, resources, workspace)
	if policy.cloud != nil {
		if err := policy.cloud.Compose(reg.AgentManifests()); err != nil {
			return err
		}
		prepare = boundPreparer(prepare, policy.cloud)
	}
	dispatcher.BindPrepare(prepare)
	deliveryCtx, stopDelivery := context.WithCancel(ctx)
	deliveryDone := make(chan struct{})
	go func() {
		defer close(deliveryDone)
		reg.RunEventDelivery(deliveryCtx)
	}()
	defer func() {
		stopDelivery()
		<-deliveryDone
	}()
	snapshots, snapshotDefinitions, err := assembleSnapshots(resources, modules, configuration.Snapshot().Values)
	if err != nil {
		return err
	}
	if err := dispatcher.Publish("snapshots", snapshotDefinitions, nil); err != nil {
		return err
	}
	// Private checkout owns its persistent table. Initialize the manager before
	// recovering Core work so a previously persisted workspace.checkout intent
	// can be reconciled immediately after startup. Agent applications already
	// construct their trusted manager during plugin provisioning; the plain
	// files fallback is assembled here with the same snapshot provider selected
	// by the configured snapshot role.
	checkoutDefinitions := make([]op.Def, 0)
	checkoutPublished := false
	for _, module := range modules {
		if application, ok := module.(*agentApplication); ok {
			defs := application.CheckoutDefinitions()
			checkoutDefinitions = append(checkoutDefinitions, defs...)
			checkoutPublished = checkoutPublished || len(defs) > 0
		}
	}
	if !checkoutPublished {
		for _, module := range modules {
			if _, ok := module.(*files.Module); !ok {
				continue
			}
			var snapshotProvider snapshotrole.Store
			providerName := snapshot.Roles[snapshotrole.Role]
			if providerName == "" {
				break
			}
			for _, provider := range modules {
				if provider.Manifest().ID != providerName {
					continue
				}
				if candidate, ok := provider.(snapshotrole.Store); ok {
					snapshotProvider = candidate
					break
				}
			}
			if snapshotProvider == nil {
				break
			}
			if err := os.MkdirAll(filepath.Join(home, "checkouts"), 0700); err != nil {
				return err
			}
			checkout, err := files.NewCheckoutManager(ctx, checkoutStore{state: state}, snapshotProvider, resourceReader, files.CheckoutConfig{Root: filepath.Join(home, "checkouts"), SourceRoots: []string{sourceRoot}, Node: node, Requester: checkoutCaller, SourceRevision: resources.SourceRevision})
			if err != nil {
				return err
			}
			if binder, ok := module.(interface {
				BindReplicaMaterializer(replicaRole.Provider) error
			}); ok {
				if err := binder.BindReplicaMaterializer(checkout.Materializer()); err != nil {
					return err
				}
				if err := reg.RefreshCapabilities(ctx, "files"); err != nil {
					return err
				}
			}
			resources.BindReplicaMaterializer(checkout.Materializer())
			checkouts = append(checkouts, checkout)
			checkoutDefinitions = append(checkoutDefinitions, checkout.Definitions()...)
			break
		}
	}
	if options.SnapshotFetcher != nil {
		for _, checkout := range checkouts {
			if err := checkout.BindSnapshotFetcher(options.SnapshotFetcher); err != nil {
				return err
			}
		}
	}
	reconcilers := map[string]host.Reconciler{}
	reconcilers["core"] = resources
	reconcilers["snapshots"] = snapshots
	for _, module := range modules {
		if reconciler, ok := module.(host.Reconciler); ok {
			reconcilers[module.Manifest().ID] = reconciler
		}
	}
	if err := manager.Recover(ctx, reconcilers); err != nil {
		return err
	}
	janitorHome, err := filepath.Abs(home)
	if err != nil {
		return err
	}
	cleanup, err := janitor.New(janitor.Config{DB: state.DB(), Home: janitorHome})
	if err != nil {
		return err
	}
	definitions := append(record.Definitions(), manager.Definitions()...)
	definitions = append(definitions, checkoutDefinitions...)
	if policy.cloud != nil {
		definitions = append(definitions, workHandoffDefinition(policy.cloud, &runtimeCloud, state.DB(), configuration.Version), runtimeCloud.workSync(policy.cloud, state.DB()))
	}
	definitions = append(definitions, cleanup.Definitions()...)
	definitions = append(definitions, localSync.Definitions()...)
	definitions = append(definitions, peerManifest.Definitions()...)
	definitions = append(definitions, dispatcher.CatalogDefinitions()...)
	definitions = append(definitions, resources.Definitions()...)
	restore, err := loadWorkspaceRestore(options.RestoreConfig, resources, modules, node, scopedPolicy)
	if err != nil {
		return err
	}
	definitions = append(definitions, workspaceCatalogDefinition(), restore.definition())
	definitions = append(definitions, delegations.Definitions()...)
	definitions = append(definitions, sessions.Definitions()...)
	definitions = append(definitions, configuration.Definitions(configPath)...)
	var wire *snapshotWire
	if options.SnapshotFetchProducer == nil && options.SnapshotFetcher == nil {
		wire = selectedSnapshotWire(modules, snapshot.Roles[snapshotrole.Role])
		if wire != nil {
			options.SnapshotFetchProducer = wire
		}
	}
	definitions = append(definitions, snapshotInspectDefinition(node, localReader, scopedPolicy), snapshotFetchDefinition(node, localReader, options.SnapshotFetchProducer))
	definitions = append(definitions, op.Def{Name: "plugin.list", Summary: "查询已加载插件能力", Risk: op.RiskRead, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Handler: func(context.Context, any, host.WorkHandle) (any, error) { return reg.Capabilities(), nil }})
	definitions = append(definitions, pluginCatalogDefinition(reg))
	definitions = append(definitions, pluginCompositionDefinition(reg))
	definitions = append(definitions, op.Def{Name: "hub.listeners", Summary: "列出本节点的全部监听与路由：面、地址、帧格式（0097）", Risk: op.RiskRead, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Handler: func(context.Context, any, host.WorkHandle) (any, error) {
		return map[string]any{"listeners": faces.List(), "routes": map[face.Name][]face.Route{face.Admin: adminMux.Routes(), face.Peer: peerMux.Routes(), face.Client: clientMux.Routes()}}, nil
	}})
	definitions = append(definitions, op.Def{Name: "hub.overview", Summary: "查询本机开发运行状态", Risk: op.RiskRead, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisAlways, Handler: func(ctx context.Context, _ any, _ host.WorkHandle) (any, error) {
		open, err := manager.Open(ctx)
		if err != nil {
			return nil, err
		}
		snapshot := configuration.Snapshot()
		return map[string]any{"node": node, "principal": authz.Identity(ctx).ID, "profile": snapshot.Node.Profile, "config_version": snapshot.Version, "work": open, "plugins": reg.Capabilities(), "development": true}, nil
	}})
	if err := dispatcher.Publish("core", definitions, nil); err != nil {
		return err
	}
	var reverse []string
	for _, route := range snapshot.Peers {
		if route.Route == "reverse" {
			reverse = append(reverse, route.Node)
		}
	}
	nodeLinks, err := newRoutedNodeChannels(ctx, state, home, node, dispatcher, record, options.PeerRoutes, mergePeerCandidates(snapshot.PeerCandidates(), options), configuredPaths(snapshot.Peers), reverse...)
	if err != nil {
		return err
	}
	nodeLinks.topology = snapshot.Topology
	runtimeCloud.links = nodeLinks
	for _, module := range modules {
		if dev, ok := module.(*development.Module); ok {
			bindDevelopment(dev, nodeLinks)
		}
	}
	if err := nodeLinks.bindSSH(home, faces, options.SSHFrom, options.SSHTo); err != nil {
		_ = nodeLinks.close(ctx)
		return err
	}
	if options.SnapshotFetcher == nil {
		if wire != nil {
			nodeLinks.hub.SetTransferHandler(wire.receive)
			resourceReader.links.Store(nodeLinks)
		}
		fetcher := nodeSnapshotFetcher{channels: nodeLinks, wire: wire}
		for _, checkout := range checkouts {
			if err := checkout.BindSnapshotFetcher(fetcher); err != nil {
				return err
			}
		}
	}
	keep := map[string]bool{}
	for _, route := range snapshot.Peers {
		if route.KeepConnected && !keep[route.Node] {
			keep[route.Node] = true
			nodeLinks.workers.Add(1)
			go nodeLinks.keepConnected(route.Node)
		}
	}
	resources.BindNodeRevoker(nodeLinks.revoke)
	peerManifest.BindWake(nodeLinks.wakeSync)
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		retErr = errors.Join(retErr, nodeLinks.close(cleanup))
	}()
	if err := dispatcher.Publish("core", []op.Def{nodeLinks.localStatus(options.SSHFrom), nodeLinks.localConnect(), nodeLinks.executionTarget(policy.cloud, home)}, nil); err != nil {
		return err
	}
	var vault *keynode.Vault
	var secretReader http.Handler
	var sshSecretEnded <-chan error
	for _, module := range modules {
		if keyModule, ok := module.(*keynode.Module); ok {
			vault, err = keyModule.LocalStore()
			if err != nil {
				return err
			}
			parameters, err := parsePluginParameters(configuration.Snapshot().Plugin)
			if err != nil {
				return err
			}
			encryption, encErr := coreNodekey.LoadOrCreateEncryption(filepath.Join(home, "state", "node-encryption-key.pem"), true)
			if encErr != nil {
				return encErr
			}
			_, signer, signErr := selfPairing(ctx, state, home)
			if signErr != nil {
				return signErr
			}
			secretReader, err = peer.NewSecretHandlerSecure(peer.NewTrust(state), vault, signer, encryption, parameters.keynodeGrants...)
			if err != nil {
				return err
			}
			if supportsSSHPasswordFD && slices.ContainsFunc(parameters.keynodeGrants, func(grant peer.SecretGrant) bool {
				return grant.HasReferencePrefix(node, sshSecretPrefix)
			}) {
				sshListener, err := faces.ListenUnix(ctx, face.Admin, sshSecretSocket(home), "keynode", face.UnixFD)
				if err != nil {
					return err
				}
				sshContext, stopSSH := context.WithCancel(ctx)
				finished := make(chan struct{})
				ended := make(chan error, 1)
				sshSecretEnded = ended
				delivery := sshSecretDelivery{authenticator: authenticator, state: state, recorder: record, reader: vault, node: node, grants: parameters.keynodeGrants}
				go func() {
					defer close(finished)
					ended <- delivery.serve(sshContext, sshListener)
				}()
				defer func() {
					stopSSH()
					_ = sshListener.Close()
					<-finished
				}()
			}
		}
	}
	if bind != nil {
		var drive *driveHost
		if vault != nil {
			drive = &driveHost{node: node, secrets: vault, policy: scopedPolicy, record: record, db: state.DB()}
		}
		for _, checkout := range checkouts {
			bind(storageRuntime{checkout: checkout, reader: resourceReader, manager: manager, drive: drive, wire: wire})
		}
	}
	var pairing *peer.Invitations
	var peerEnded <-chan error
	if listen.Peer != "" {
		peerServer, peerListener, invitations, err := startPairing(ctx, state, home, listen.Peer, faces)
		if err != nil {
			return err
		}
		pairing = invitations
		if err := peerMux.Mount("GET /node", face.WS, http.HandlerFunc(nodeLinks.accept)); err != nil {
			return err
		}
		if secretReader != nil {
			// 首次Accept前设置；配对可不带证书，取秘handler始终要求节点证书。
			peerServer.TLSConfig.ClientAuth = tls.RequestClientCert
			if err := peerMux.Mount("/secrets/get", face.HTTPJSON, secretReader); err != nil {
				return err
			}
		}
		if err := peerMux.Mount("/", face.HTTPJSON, peerServer.Handler); err != nil {
			return err
		}
		// 握手完成前可达的代码只有握手与配对，按来源 IP 限速（0054、0097）。
		peerServer.Handler = face.RateLimit(10, 40, peerMux)
		defer func() {
			shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := peerServer.Shutdown(shutdown); err != nil {
				retErr = errors.Join(retErr, err, peerServer.Close())
			}
			_ = peerListener.Close()
		}()
		ended := make(chan error, 1)
		peerEnded = ended
		go func() { ended <- peerServer.Serve(peerListener) }()
	}
	links := newSetupLinks()
	var clientBase string
	var clientEnded <-chan error
	if listen.Client != "" {
		clientListener, err := faces.ListenTCP(ctx, face.Client, listen.Client, "core")
		if err != nil {
			return err
		}
		defer clientListener.Close()
		authority := clientListener.Addr().String()
		mcpAddress = "http://" + authority + "/mcp"
		clientBase = "http://" + authority
		var public *url.URL
		if listen.PublicURL != "" {
			clientBase = strings.TrimSuffix(listen.PublicURL, "/")
			if public, err = url.Parse(clientBase); err != nil {
				return err
			}
		}
		chat, err := configuredChatOAuth(ctx, state, clientBase, snapshot.MCPClients)
		if err != nil {
			return err
		}
		mcpHandler, err := newMCPHandler(tokens, dispatcher, authority, public, chat, policy.cloud)
		if err != nil {
			return err
		}
		clientServer := face.NewServer(securityHeaders(clientMux))
		closing := make(chan struct{})
		clientServer.RegisterOnShutdown(func() { close(closing) })
		surface, err := newClientFace(node, tokens, dispatcher.Call, feed.New(state.DB()), links, authority, clientBase, closing)
		if err != nil {
			return err
		}
		surface.chatOAuth = chat
		surface.nodes = nodeLinks
		surface.restore = restore

		surface.terminals, err = loadWorkspaceTerminals(options.TerminalConfig)
		if err != nil {
			return err
		}
		if store := runtimeCloud.desktops.images; store != nil {
			raw := artifactHTTP(store)
			if err := clientMux.MountFunc("/raw/", face.Static, func(w http.ResponseWriter, r *http.Request) {
				if surface.requireHost(w, r) {
					raw.ServeHTTP(w, r)
				}
			}); err != nil {
				return err
			}
		}
		if err := surface.mount(clientMux, mcpHandler, options.OAuthHandler); err != nil {
			return err
		}
		defer func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := clientServer.Shutdown(cleanup); err != nil {
				retErr = errors.Join(retErr, err, clientServer.Close())
			}
		}()
		ended := make(chan error, 1)
		clientEnded = ended
		go func() { ended <- clientServer.Serve(clientListener) }()
	}
	if slices.Contains(selectedPluginIDs(snapshot.Values, workspace, demo), "agent") {
		for _, module := range modules {
			if inbox, ok := module.(*collab.Module); ok {
				stopNotices := startAgentNotices(ctx, state, inbox, log.Logger())
				defer stopNotices()
				break
			}
		}
	}
	adminRoutes := map[string]http.Handler{
		"POST /pairing/invite":    inviteHandler(authenticator, state, record, node, pairing),
		"POST /client/login-link": loginLinkHandler(authenticator, state, record, node, links, func() string { return clientBase }),
		"POST /invoke":            invokeHandler(authenticator, dispatcher.Call),
		"POST /node/invoke":       nodeLinks.handler(authenticator),
		"GET /health": http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ready":true}`))
		}),
	}
	if vault != nil {
		for _, action := range []string{"set", "delete", "list", "backup"} {
			adminRoutes["POST /secrets/"+action] = secretAdminHandler(authenticator, state, record, vault, node, action)
		}
	}
	for _, action := range []string{"issue", "list", "revoke"} {
		adminRoutes["POST /client/"+action] = clientKeysHandler(authenticator, state, record, tokens, node, action)
	}
	patterns := slices.Sorted(maps.Keys(adminRoutes))
	for _, pattern := range patterns {
		if err := adminMux.Mount(pattern, face.HTTPJSON, adminRoutes[pattern]); err != nil {
			return err
		}
	}
	server := face.NewServer(adminMux)
	defer server.Close()
	ended := make(chan error, 1)
	go func() { ended <- server.Serve(listener) }()
	select {
	case <-ctx.Done():
	case err := <-sshSecretEnded:
		if !errors.Is(err, net.ErrClosed) {
			retErr = err
		}
	case err := <-clientEnded:
		if !errors.Is(err, http.ErrServerClosed) {
			retErr = err
		}
	case err := <-peerEnded:
		if !errors.Is(err, http.ErrServerClosed) {
			retErr = err
		}
	case err := <-ended:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdown); err != nil {
		retErr = errors.Join(retErr, err, server.Close())
	}
	return retErr
}

// writeResult 是管理面的结果写法：操作错误映射为 HTTP 状态码（旧行为，CLI 依赖它）。
func writeResult(w http.ResponseWriter, result op.Result) {
	httpjson.WriteResult(w, result, httpjson.StatusFromError)
}

// effectiveListen 以配置为准，命令行参数只作临时覆盖（0097 决定 2）。
// --mcp-listen 是 --client-listen 的旧名。
func effectiveListen(configured config.Listen, options ServeOptions) config.Listen {
	if options.PeerListen != "" {
		configured.Peer = options.PeerListen
	}
	if options.ClientListen != "" {
		configured.Client = options.ClientListen
	} else if options.MCPListen != "" {
		configured.Client = options.MCPListen
	}
	return configured
}

// mergePeerCandidates 合并 [[peers]] 与命令行路线；命令行给出的节点整体覆盖配置。
func mergePeerCandidates(configured map[string][]string, options ServeOptions) map[string][]string {
	out := map[string][]string{}
	for node, list := range configured {
		if _, cli := options.PeerRoutes[node]; cli {
			continue
		}
		if _, cli := options.PeerRouteCandidates[node]; cli {
			continue
		}
		out[node] = list
	}
	for node, list := range options.PeerRouteCandidates {
		out[node] = list
	}
	return out
}

// validatePeerListen 只要求 IP:端口；节点面可以监听非回环地址（0097），
// 身份靠签名握手，握手前限速。
func validatePeerListen(address string) error {
	if address == "" {
		return nil
	}
	host, port, err := net.SplitHostPort(address)
	if _, parseErr := netip.ParseAddr(host); err != nil || parseErr != nil || port == "" {
		return errs.New(errs.InvalidInput, "peer_listen_invalid", "节点面监听须为 IP:端口，例如 127.0.0.1:17420")
	}
	return nil
}
