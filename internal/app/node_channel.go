package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/wqfc09/unimi/core/contract/envelope"
	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	transportrole "github.com/wqfc09/unimi/core/contract/roles/transport"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/config"
	"github.com/wqfc09/unimi/core/core/dispatch"
	"github.com/wqfc09/unimi/core/core/obs"
	"github.com/wqfc09/unimi/core/core/resource/peer"
	"github.com/wqfc09/unimi/core/core/store"
	coresync "github.com/wqfc09/unimi/core/core/sync"
)

// 探测成功时保留已认证的连接，避免二次握手。
type peerRouteTransport struct {
	probe func(context.Context, transportrole.Endpoint) (transportrole.Quality, error)
}

func (peerRouteTransport) Scheme() string { return string(transportrole.SchemeDirect) }
func (peerRouteTransport) Endpoints(context.Context) ([]transportrole.Endpoint, error) {
	return nil, nil
}
func (peerRouteTransport) Dial(context.Context, transportrole.Endpoint) (net.Conn, error) {
	return nil, errors.New("peer channel owns websocket dial")
}
func (peerRouteTransport) Listen(context.Context) (net.Listener, error) {
	return nil, errors.New("peer channel owns websocket listen")
}
func (peerRouteTransport) Properties() transportrole.Properties {
	return transportrole.Properties{Encrypted: true, Relayed: false}
}
func (p peerRouteTransport) Probe(ctx context.Context, endpoint transportrole.Endpoint) (transportrole.Quality, error) {
	u, err := url.Parse(endpoint.Address)
	if err != nil || u.Host == "" || u.Scheme != "wss" {
		return transportrole.Quality{}, errors.New("peer_route_address_invalid")
	}
	return p.probe(ctx, endpoint)
}

type nodeCallRequest struct {
	Target  string     `json:"target"`
	Request op.Request `json:"request"`
}

type nodeChannels struct {
	topology   config.Topology
	ctx        context.Context
	cancel     context.CancelFunc
	state      *store.Store
	node       string
	dispatcher *dispatch.Dispatcher
	record     *obs.Recorder
	hub        *peer.Channels
	replica    *coresync.Replica
	receiver   *coresync.Consumer
	syncAuthz  *authz.Delegations
	// syncPrincipal is the local owner used for the existing node-entry
	// authorization path when requesting sync.* from a peer.
	syncPrincipal    string
	paths            routeTable
	restricted       map[string]bool
	routeKinds       map[*peer.Channel]string
	lastFailures     map[string]string
	routes           map[string][]string
	reverse          map[string]bool
	mu               sync.Mutex
	closed           bool
	active           map[*peer.Channel]struct{}
	outbound         map[string]*peer.Channel
	directRetryAfter map[string]time.Time
	wake             chan struct{}
	syncDone         chan struct{}
	workers          sync.WaitGroup
}

func validatePeerRoutes(self string, routes map[string]string) error {
	for node, address := range routes {
		kind, _, err := ids.Parse(node)
		if err != nil || kind != ids.KindNode || node == self {
			return errs.New(errs.InvalidInput, "peer_route_node_invalid", "节点路由需要不同于本机的合法node_标识")
		}
		u, err := url.Parse(address)
		if err != nil || u.Scheme != "wss" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return errs.New(errs.InvalidInput, "peer_route_address_invalid", "节点路由需要无用户信息、查询串和片段的wss地址")
		}
	}
	return nil
}

func validatePeerRouteCandidates(self string, routes map[string][]string) error {
	for node, addresses := range routes {
		kind, _, err := ids.Parse(node)
		if err != nil || kind != ids.KindNode || node == self || len(addresses) == 0 {
			return errs.New(errs.InvalidInput, "peer_route_node_invalid", "节点路由候选需要合法且不同于本机的node_标识，并至少提供一个地址")
		}
		for _, address := range addresses {
			u, err := url.Parse(address)
			if err != nil || u.Scheme != "wss" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
				return errs.New(errs.InvalidInput, "peer_route_address_invalid", "节点路由候选需要无用户信息、查询串和片段的wss地址")
			}
		}
	}
	return nil
}

// orderedPeerRoutes keeps the explicitly configured primary route first, then
// appends fallback candidates once each. A duplicated endpoint must not cause
// a second handshake attempt after a transient failure, because the first
// attempt may have reached the peer and its outcome is already ambiguous.
func orderedPeerRoutes(primary string, candidates []string) []string {
	result := make([]string, 0, 1+len(candidates))
	seen := make(map[string]struct{}, 1+len(candidates))
	for _, address := range append([]string{primary}, candidates...) {
		if address == "" {
			continue
		}
		if _, exists := seen[address]; exists {
			continue
		}
		seen[address] = struct{}{}
		result = append(result, address)
	}
	return result
}

func newNodeChannels(ctx context.Context, state *store.Store, home, node string, dispatcher *dispatch.Dispatcher, record *obs.Recorder, routes map[string]string) (*nodeChannels, error) {
	return newRoutedNodeChannels(ctx, state, home, node, dispatcher, record, routes, nil, nil)
}

func newRoutedNodeChannels(ctx context.Context, state *store.Store, home, node string, dispatcher *dispatch.Dispatcher, record *obs.Recorder, routes map[string]string, candidates map[string][]string, paths routeTable, reverse ...string) (*nodeChannels, error) {
	ctx, cancel := context.WithCancel(ctx)
	m := &nodeChannels{ctx: ctx, cancel: cancel, state: state, node: node, dispatcher: dispatcher, record: record, syncAuthz: authz.NewDelegations(state, node), routes: make(map[string][]string), active: make(map[*peer.Channel]struct{}), outbound: make(map[string]*peer.Channel), wake: make(chan struct{}, 1), syncDone: make(chan struct{})}
	m.paths = paths
	m.restricted = map[string]bool{}
	for key, path := range paths {
		if path.traffic != nil || path.proxyOnly {
			m.restricted[key.node] = true
		}
	}
	m.routeKinds = make(map[*peer.Channel]string)
	m.lastFailures = make(map[string]string)
	m.reverse = make(map[string]bool)
	m.directRetryAfter = make(map[string]time.Time)
	for _, node := range reverse {
		m.reverse[node] = true
	}
	for node, address := range routes {
		m.routes[node] = orderedPeerRoutes(address, nil)
	}
	for node, addresses := range candidates {
		if len(addresses) > 0 {
			primary := ""
			if existing := m.routes[node]; len(existing) > 0 {
				primary = existing[0]
			}
			m.routes[node] = orderedPeerRoutes(primary, addresses)
		}
	}
	card, key, err := selfPairing(ctx, state, home)
	if err != nil {
		cancel()
		return nil, err
	}
	m.hub, err = peer.NewChannels(state, card, key, func(ctx context.Context, frame envelope.Message, request op.Request) op.Result {
		if !m.begin() {
			return op.Result{Op: frame.Op, Err: errs.New(errs.Cancelled, "node_channel_stopping", "节点服务正在结束")}
		}
		defer m.workers.Done()
		if !m.accepts(ctx, frame.From, operationTraffic(request.Name)) {
			return op.Result{Op: frame.Op, Err: errs.Normalize(blockedTraffic())}
		}
		result := dispatcher.CallFromNode(ctx, frame.Op, frame.Parent, request)
		if result.Err == nil {
			switch request.Name {
			case envelope.SyncSummary:
				_ = m.replica.MarkSummarySeen(ctx, frame.From, time.Now().UTC())
			case envelope.SyncPull, envelope.SyncResync:
				_ = m.replica.MarkPeerSeen(ctx, frame.From, time.Now().UTC())
			}
		}
		if result.Err == nil && request.Name == envelope.SyncPull {
			if events, ok := result.Data.([]event.Event); ok {
				for _, item := range events {
					if err := m.state.MarkRemoteSent(ctx, frame.From, item.Node, item.Resource, item.Seq); err != nil {
						// Do not return a pull response without a durable claim:
						// the receiver would ACK an event that janitor or a crash
						// could no longer reconcile. The read is safe to retry.
						result.Err = errs.Normalize(err)
						result.Data = nil
						break
					}
					// The request callback runs before response encoding/writing;
					// keep a retryable pending claim until the sender has a
					// definite wire-write result. A marshal/connection crash leaves
					// the claim eligible for retry instead of a false sent marker.
				}
			}
		}
		return result
	})
	if err != nil {
		cancel()
		return nil, err
	}
	receiver, err := coresync.NewConsumer(state, "node:"+node)
	if err != nil {
		cancel()
		return nil, err
	}
	replica, err := coresync.New(state.DB(), node)
	if err != nil {
		cancel()
		return nil, err
	}
	m.receiver, m.replica = receiver, replica
	m.hub.SetPeerSeenHandler(func(ctx context.Context, peerNode string) {
		if peer.PeerMessageType(ctx) == envelope.Event {
			return
		}
		_ = m.replica.MarkPeerSeen(ctx, peerNode, time.Now().UTC())
	})
	if err := state.DB().QueryRowContext(ctx, `SELECT id FROM authz_principal WHERE is_owner=1 LIMIT 1`).Scan(&m.syncPrincipal); err != nil || m.syncPrincipal == "" {
		m.syncPrincipal = string(ids.NewPrincipal())
	}
	m.hub.SetEventHandler(func(ctx context.Context, item event.Event) (envelope.AckBody, error) {
		result, err := receiver.Receive(ctx, item, func(ctx context.Context, tx *sql.Tx, item event.Event) error {
			if err := m.replica.MarkPeerSeenTx(ctx, tx, item.Node, time.Now().UTC()); err != nil {
				return err
			}
			return coresync.ApplyEvent(ctx, tx, item)
		})
		if err != nil {
			return envelope.AckBody{}, err
		}
		if result.Disposition == coresync.Duplicate || result.Disposition == coresync.Gap || result.Disposition == coresync.Pending {
			_ = m.replica.MarkPeerSeen(ctx, item.Node, time.Now().UTC())
		}
		if result.Ack == nil {
			return envelope.AckBody{}, peer.ErrEventNoAck
		}
		return *result.Ack, nil
	})
	m.hub.SetEventTypes(string(event.NodeStateChanged), string(event.WorkspaceUpdated))
	m.hub.EnableSync()
	// ACKs update the durable sender cursor; no in-memory delivery marker is
	// treated as evidence of remote application.
	m.hub.SetAckHandler(func(ctx context.Context, ack envelope.AckBody) {
		peerNode := peer.PeerFromContext(ctx)
		if peerNode == "" {
			return
		}
		_ = m.replica.MarkPeerSeen(ctx, peerNode, time.Now().UTC())
		for _, item := range ack.Events {
			if item.SourceNode != m.node || item.AppliedSeq < 1 {
				continue
			}
			// sync_remote_sent is the authorization-at-send evidence. A later
			// expiry/revocation must not strand an already transmitted event's ACK.
			_ = m.state.RecordRemoteApplied(ctx, peerNode, item.SourceNode, item.ResourceID, item.AppliedSeq)
		}
	})
	for _, path := range paths {
		if path.kind == "lan" {
			m.workers.Add(1)
			go m.monitorLAN()
			break
		}
	}
	go m.runSyncLoop()
	return m, nil
}
func (m *nodeChannels) begin() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return false
	}
	m.workers.Add(1)
	return true
}

// trustedLocked与撤销回调共用m.mu，防止已撤销节点在握手结束后重新登记。
func (m *nodeChannels) trustedLocked(channel *peer.Channel) error {
	if m.closed {
		return errs.New(errs.Cancelled, "node_channel_stopping", "节点服务正在结束")
	}
	session := channel.Session()
	public, err := peer.NewTrust(m.state).PublicKey(m.ctx, session.Node)
	if err != nil {
		return err
	}
	if public != session.PublicKey {
		return errs.New(errs.PermissionDenied, "node_key_mismatch", "节点当前固定公钥与已握手身份不一致")
	}
	return nil
}

func (m *nodeChannels) register(channel *peer.Channel) {
	m.mu.Lock()
	err := m.trustedLocked(channel)
	if err == nil {
		m.active[channel] = struct{}{}
	}
	m.mu.Unlock()
	if err != nil {
		_ = channel.Close()
		return
	}
	_ = m.replica.MarkPeerSeen(m.ctx, channel.Session().Node, time.Now().UTC())
	m.watch(channel)
}
func (m *nodeChannels) watch(channel *peer.Channel) {
	go func() {
		<-channel.Done()
		m.mu.Lock()
		delete(m.active, channel)
		delete(m.routeKinds, channel)
		node := channel.Session().Node
		current := m.outbound[node] == channel
		if current {
			delete(m.outbound, node)
		}
		m.mu.Unlock()
	}()
}
func (m *nodeChannels) connection(target string) (*peer.Channel, error) {
	return m.connectionContext(m.ctx, target)
}

func (m *nodeChannels) connectionContext(ctx context.Context, target string) (*peer.Channel, error) {
	return m.connectionFor(ctx, target, "control")
}
func (m *nodeChannels) connectionFor(ctx context.Context, target, class string) (*peer.Channel, error) {
	addresses, ok := m.routes[target]
	if !ok && !m.reverse[target] {
		return nil, errs.New(errs.Unavailable, "peer_route_missing", "没有该目标的显式本次运行路由，请使用serve --peer指定")
	}
	reverse := m.reverse[target] && m.allowed(target, "", class)
	if m.restricted[target] {
		filtered := make([]string, 0, len(addresses))
		for _, addr := range addresses {
			if m.allowed(target, addr, class) {
				filtered = append(filtered, addr)
			}
		}
		addresses = filtered
		if len(addresses) == 0 && !reverse {
			return nil, blockedTraffic()
		}
	}
	var channel *peer.Channel
	var kind string
	var existing *peer.Channel
	var lastErr error
	for {
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return nil, errs.New(errs.Cancelled, "node_channel_stopping", "节点服务正在结束")
		}
		existing = m.outbound[target]
		if existing != nil && !m.allowed(target, existing.SocketPath().Route, class) {
			existing = nil
		}
		if existing != nil {
			select {
			case <-existing.Done():
				delete(m.outbound, target)
				existing = nil
			default:
			}
		}
		if existing == nil {
			for ch := range m.routeKinds {
				if ch.Session().Node != target || !m.allowed(target, ch.SocketPath().Route, class) {
					continue
				}
				select {
				case <-ch.Done():
					continue
				default:
				}
				existing = ch
				m.outbound[target] = ch
				break
			}
		}
		direct := existing != nil
		if !direct && reverse {
			for ch := range m.active {
				if ch.Session().Node != target || ch.SocketPath().Route != "" {
					continue
				}
				select {
				case <-ch.Done():
					continue
				default:
				}
				existing = ch
				break
			}
		}
		// 直连失败后重新在锁内选择，允许使用握手期间才到达的回连。
		if existing != nil && (direct || lastErr != nil || len(addresses) == 0 || time.Now().Before(m.directRetryAfter[target])) {
			err := m.trustedLocked(existing)
			if err != nil {
				delete(m.outbound, target)
			} else if !direct && lastErr != nil && ctx.Err() == nil {
				m.directRetryAfter[target] = time.Now().Add(5 * time.Second)
			}
			m.mu.Unlock()
			if err != nil {
				_ = existing.Close()
				return nil, err
			}
			return existing, nil
		}
		m.mu.Unlock()
		if lastErr != nil {
			return nil, lastErr
		}
		if len(addresses) == 0 {
			return nil, errs.New(errs.Unavailable, "reverse_peer_offline", "工作机尚未建立可信回连")
		}
		channel, kind, lastErr = m.dialDirect(ctx, target, addresses, existing != nil)
		if lastErr != nil && ctx.Err() == nil {
			m.mu.Lock()
			m.lastFailures[target] = errs.Normalize(lastErr).Reason
			m.mu.Unlock()
		}
		if channel != nil {
			break
		}
	}
	m.mu.Lock()
	if err := m.trustedLocked(channel); err != nil {
		m.mu.Unlock()
		_ = channel.Close()
		return nil, err
	}
	existing = m.outbound[target]
	if existing != nil {
		select {
		case <-existing.Done():
			existing = nil
		default:
		}
	}
	if existing != nil && m.allowed(target, existing.SocketPath().Route, class) && existing.Session().PublicKey == channel.Session().PublicKey {
		m.mu.Unlock()
		_ = channel.Close()
		return existing, nil
	}
	// 活动表和出站表在相同撤销锁内一次登记，不经过解锁后的二次register。
	m.active[channel] = struct{}{}
	m.outbound[target] = channel
	m.routeKinds[channel] = kind
	delete(m.lastFailures, target)
	delete(m.directRetryAfter, target)
	m.mu.Unlock()
	// 不同流量可共存，切换首选线路时保留其他已授权传输。
	if existing != nil && existing.Session().PublicKey != channel.Session().PublicKey {
		_ = existing.Close()
	}
	m.watch(channel)
	_ = m.replica.MarkPeerSeen(m.ctx, target, time.Now().UTC())
	return channel, nil
}

// runSyncLoop drives the smallest complete T10 scheduling slice. Summary
// cadence follows sync_peer.mode; pending event delivery is checked on every
// cycle so an immediate event does not wait for the next summary period.
func (m *nodeChannels) runSyncLoop() {
	defer close(m.syncDone)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-ticker.C:
			m.syncCycle()
		case <-m.wake:
			m.syncCycle()
		}
	}
}

func (m *nodeChannels) syncCycle() {
	ctx, cancel := context.WithTimeout(m.ctx, 10*time.Second)
	defer cancel()
	_, _ = m.replica.RefreshStale(ctx, time.Now().UTC())
	rows, err := m.state.DB().QueryContext(ctx, `SELECT p.peer,p.mode,COALESCE(p.last_summary_at,0) FROM sync_peer p JOIN res_node n ON n.id=p.peer WHERE n.state='trusted' ORDER BY p.peer`)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var target, mode string
		var last int64
		if err := rows.Scan(&target, &mode, &last); err != nil {
			return
		}
		// Bound each peer independently. One offline route must not consume the
		// whole cycle budget and starve healthy peers later in the list.
		peerCtx, peerCancel := context.WithTimeout(ctx, 5*time.Second)
		channel, err := m.connectionContext(peerCtx, target)
		if err != nil {
			peerCancel()
			continue
		}
		m.sendPending(peerCtx, target, channel)
		resources, err := m.replica.PeerResources(peerCtx, target)
		if err != nil {
			peerCancel()
			continue
		}
		interval := 15 * time.Minute
		if mode == "linked" {
			interval = 30 * time.Second
		}
		if len(resources) > 0 && (last == 0 || time.Since(time.UnixMilli(last)) >= interval) {
			m.sendSummary(peerCtx, target, channel, resources)
		}
		peerCancel()
	}
}

func (m *nodeChannels) sendSummary(ctx context.Context, target string, channel *peer.Channel, resources []string) {
	if len(resources) == 0 || m.syncPrincipal == "" {
		return
	}
	authorized := false
	for start := 0; start < len(resources); start += 100 {
		end := start + 100
		if end > len(resources) {
			end = len(resources)
		}
		processed, err := m.sendSummaryBatch(ctx, target, channel, resources[start:end])
		if err != nil {
			if syncCadenceBlocked(err) {
				// Permission/feature denials are a stable state for this
				// connection or grant. Record this attempt so a one-second
				// scheduler tick cannot hammer the source. A manifest change
				// explicitly wakes the loop; grant changes retry at cadence.
				_, _ = m.state.DB().ExecContext(ctx, `UPDATE sync_peer SET last_summary_at=? WHERE peer=?`, time.Now().UTC().UnixMilli(), target)
			}
			return
		}
		authorized = authorized || processed
	}
	now := time.Now().UTC().UnixMilli()
	if !authorized {
		// A fully denied manifest still records the attempt, so an expired grant
		// cannot make the one-second scheduler spin. Manifest and authorization
		// changes are retried on the normal cadence.
		_, _ = m.state.DB().ExecContext(ctx, `UPDATE sync_peer SET last_summary_at=? WHERE peer=?`, now, target)
		return
	}
	_, _ = m.state.DB().ExecContext(ctx, `UPDATE sync_peer SET last_summary_at=?,last_seen_at=?,stale=0 WHERE peer=?`, now, now, target)
}

func syncCadenceBlocked(err error) bool {
	normalized := errs.Normalize(err)
	if normalized == nil {
		return false
	}
	return normalized.Code == errs.PermissionDenied || normalized.Code == errs.Precondition || normalized.Reason == "node_feature_unavailable" || normalized.Reason == "sync_resync_unavailable"
}

// sendSummaryBatch splits a mixed manifest batch when the source rejects one
// resource. This keeps an expired or revoked grant from starving authorized
// resources in the same bootstrap manifest. A singleton permission denial is
// skipped; transport and source failures remain visible to the scheduler.
func (m *nodeChannels) sendSummaryBatch(ctx context.Context, target string, channel *peer.Channel, resources []string) (bool, error) {
	response, err := channel.CallSync(ctx, m.syncPrincipal, envelope.SyncSummary, coresync.SummaryInput{ResourceIDs: resources})
	if err != nil {
		return false, err
	}
	if !response.OK {
		if len(resources) > 1 {
			mid := len(resources) / 2
			left, err := m.sendSummaryBatch(ctx, target, channel, resources[:mid])
			if err != nil {
				return false, err
			}
			right, err := m.sendSummaryBatch(ctx, target, channel, resources[mid:])
			return left || right, err
		}
		if response.Error != nil && response.Error.Code == errs.PermissionDenied {
			return false, nil
		}
		if response.Error != nil {
			return false, errs.New(response.Error.Code, response.Error.Reason, response.Error.Message)
		}
		return false, errs.New(errs.Unavailable, "sync_summary_failed", "同步摘要未完成")
	}
	var summary envelope.Summary
	if err := json.Unmarshal(response.Data, &summary); err != nil {
		return false, err
	}
	if summary.Node != target {
		return false, errs.New(errs.PermissionDenied, "sync_summary_source_mismatch", "同步摘要来源节点与连接对端不一致")
	}
	if err := m.pullMissing(ctx, target, channel, summary); err != nil {
		if syncCadenceBlocked(err) {
			_, _ = m.state.DB().ExecContext(ctx, `UPDATE sync_peer SET last_summary_at=? WHERE peer=?`, time.Now().UTC().UnixMilli(), target)
		}
		return false, err
	}
	return true, nil
}

func validatePulledEvent(item event.Event, source, resource string, since int64) error {
	if item.Node != source || item.Resource != resource || item.Seq <= since {
		return errs.New(errs.PermissionDenied, "sync_pull_scope_mismatch", "同步补拉事件来源或资源与请求范围不一致").With("resource", resource)
	}
	return nil
}

func (m *nodeChannels) pullMissing(ctx context.Context, target string, channel *peer.Channel, summary envelope.Summary) error {
	for resource, remoteSeq := range summary.Versions {
		for {
			cursor, err := m.state.Cursor(ctx, "node:"+m.node, target, resource)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			since := int64(0)
			if err == nil {
				// Re-pull from applied_seq so a crash after durable receipt but
				// before projection retries the pending event instead of skipping it.
				since = cursor.AppliedSeq
			}
			if remoteSeq <= since {
				// The event may have been applied before its ACK was lost. Reconcile
				// the durable applied cursor on every summary instead of waiting for
				// another event to trigger a duplicate ACK.
				if since > 0 {
					if summary.Node == "" {
						return errs.New(errs.InvalidInput, "sync_summary_source_missing", "同步摘要缺少来源节点").With("resource", resource)
					}
					ack := envelope.AckBody{Events: []envelope.AckEvent{{SourceNode: summary.Node, ResourceID: resource, AppliedSeq: since}}}
					if err := channel.SendAck(ctx, ack); err != nil {
						return err
					}
				}
				break
			}
			response, err := channel.CallSync(ctx, m.syncPrincipal, envelope.SyncPull, coresync.PullInput{ResourceIDs: []string{resource}, Since: map[string]string{resource: strconv.FormatInt(since, 10)}})
			if err != nil || !response.OK {
				if err != nil {
					return err
				}
				if response.Error != nil {
					return errs.New(response.Error.Code, response.Error.Reason, response.Error.Message).With("resource", resource)
				}
				return errs.New(errs.Unavailable, "sync_pull_failed", "同步补拉未完成").With("resource", resource)
			}
			var events []event.Event
			if err := json.Unmarshal(response.Data, &events); err != nil {
				return err
			}
			if len(events) == 0 {
				return errs.New(errs.Precondition, "sync_resync_unavailable", "同步补拉未返回缺口事件，资源专用重同步尚未接入").With("resource", resource)
			}
			for _, item := range events {
				if err := validatePulledEvent(item, target, resource, since); err != nil {
					return err
				}
				result, err := m.receiver.Receive(ctx, item, func(ctx context.Context, tx *sql.Tx, item event.Event) error {
					if err := m.replica.MarkPeerSeenTx(ctx, tx, target, time.Now().UTC()); err != nil {
						return err
					}
					return coresync.ApplyEvent(ctx, tx, item)
				})
				if err != nil {
					return err
				}
				if result.Disposition == coresync.Gap || result.Disposition == coresync.Pending {
					return errs.New(errs.Unavailable, "sync_pull_gap", "同步补拉仍存在序号缺口").With("resource", resource)
				}
				if result.Ack != nil {
					if err := channel.SendAck(ctx, *result.Ack); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

func (m *nodeChannels) sendPending(ctx context.Context, target string, channel *peer.Channel) {
	events, err := m.state.PendingForPeer(ctx, target, 100)
	if err != nil {
		return
	}
	for _, item := range events {
		// Only events marked "immediate" are pushed out of cadence. Other
		// metadata is discovered by the next resource-scoped summary/pull.
		if item.Type != string(event.NodeStateChanged) || m.syncAuthz.CheckSyncPeer(ctx, target, envelope.SyncPull, []string{item.Resource}) != nil {
			continue
		}
		// Persist authorization-at-send evidence before writing the frame. The
		// receiver can apply and ACK immediately, before SendEvent returns.
		if err := m.state.MarkRemoteSent(ctx, target, item.Node, item.Resource, item.Seq); err != nil {
			continue
		}
		if err := channel.SendEvent(ctx, item); err != nil {
			if !peer.SendAttempted(err) {
				_ = m.state.ForgetRemoteSent(ctx, target, item.Node, item.Resource, item.Seq)
			}
			continue
		}
		_ = m.state.ConfirmRemoteSent(ctx, target, item.Node, item.Resource, item.Seq)
		_ = m.replica.MarkPeerSeen(ctx, target, time.Now().UTC())
	}
}

func (m *nodeChannels) wakeSync() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}
func (m *nodeChannels) close(ctx context.Context) error {
	m.cancel()
	m.mu.Lock()
	m.closed = true
	active := make([]*peer.Channel, 0, len(m.active))
	for channel := range m.active {
		active = append(active, channel)
	}
	m.mu.Unlock()
	for _, channel := range active {
		_ = channel.Close()
	}
	done := make(chan struct{})
	go func() { m.workers.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		return errs.New(errs.Timeout, "node_channel_drain_timeout", "节点调用未在关闭预算内结束")
	}
	select {
	case <-m.syncDone:
		return nil
	case <-ctx.Done():
		return errs.New(errs.Timeout, "node_channel_drain_timeout", "节点调用未在关闭预算内结束")
	}
}

// accept将尚未完成签名互验的升级连接也纳入Serve关闭预算。
func (m *nodeChannels) accept(w http.ResponseWriter, r *http.Request) {
	if !m.begin() {
		http.Error(w, "node_channel_stopping", http.StatusServiceUnavailable)
		return
	}
	defer m.workers.Done()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stop := context.AfterFunc(m.ctx, cancel)
	defer stop()
	m.hub.Handler(m.register).ServeHTTP(w, r.WithContext(ctx))
}

func (m *nodeChannels) handler(authenticator Authenticator) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		principal, err := authenticator.Authenticate(r)
		if err != nil {
			writeResult(w, op.Result{Err: errs.Normalize(err)})
			return
		}
		kind, _, err := ids.Parse(principal.ID)
		if err != nil || kind != ids.KindPrincipal || principal.ViaNode != "" {
			writeResult(w, op.Result{Err: errs.New(errs.PermissionDenied, "local_identity_required", "节点转发需要本机已认证身份")})
			return
		}
		var request nodeCallRequest
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, envelope.MaxBodyBytes+(16<<10)))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&request) != nil || decoder.Decode(new(any)) != io.EOF {
			writeResult(w, op.Result{Err: errs.New(errs.InvalidInput, "node_request_invalid", "节点调用请求格式无效")})
			return
		}
		if !m.begin() {
			writeResult(w, op.Result{Err: errs.New(errs.Cancelled, "node_channel_stopping", "节点服务正在结束")})
			return
		}
		defer m.workers.Done()
		writeResult(w, m.call(authz.WithPrincipal(r.Context(), principal), request))
	}
}

func (m *nodeChannels) call(ctx context.Context, input nodeCallRequest) op.Result {
	return m.callOn(ctx, input, nil)
}

// 本机目录刷新可指定已认证的通道，断开后不代替用户拨号。
func (m *nodeChannels) callOn(ctx context.Context, input nodeCallRequest, channel *peer.Channel) (result op.Result) {
	id := ids.NewOp()
	result.Op = id
	principal := authz.Identity(ctx)
	var err error
	entry := "cli"
	if principal.TokenHash != "" {
		entry = "dashboard"
	}
	ctx, err = m.record.Begin(ctx, obs.Meta{Op: id, Node: m.node, Module: "core", Name: input.Request.Name, Entry: entry, Principal: principal.ID, Client: principal.Client, Target: input.Target})
	if err != nil {
		result.Err = errs.Normalize(err)
		return
	}
	defer func() {
		if result.Err != nil {
			result.Err.Op = id
		}
		if err := m.record.End(ctx, result.Err); err != nil {
			failure := errs.New(errs.UnknownOutcome, "node_call_not_recorded", "节点调用已结束但本机结果索引无法记录，请查询原目标操作")
			failure.Op = id
			failure.SideEffect = errs.SideEffectPossible
			result.Err = failure
		}
	}()
	risk, known := m.dispatcher.Risk(input.Request.Name)
	if !known {
		risk = op.RiskWrite
	}
	if err := (authz.LocalPolicy{}).Check(ctx, authz.Request{Node: m.node, Operation: input.Request.Name, Risk: risk}); err != nil {
		result.Err = errs.Normalize(err)
		if auditErr := authz.Audit(ctx, m.state.DB(), id, input.Request.Name, risk, "denied", result.Err.Code); auditErr != nil {
			result.Err = errs.Normalize(auditErr)
		}
		return
	}
	if err := authz.Audit(ctx, m.state.DB(), id, input.Request.Name, risk, "allowed", ""); err != nil {
		result.Err = errs.Normalize(err)
		return
	}
	kind, _, parseErr := ids.Parse(input.Target)
	if parseErr != nil || kind != ids.KindNode || input.Target == m.node || input.Request.Name == "" {
		result.Err = errs.New(errs.InvalidInput, "node_target_invalid", "跨节点调用需要不同于本机的合法目标和操作名")
		return
	}
	if input.Request.IfVersion != nil {
		result.Err = errs.New(errs.Precondition, "node_if_version_unsupported", "节点信封v1未定义if_version传输，不能忽略该约束")
		return
	}
	callCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	stop := context.AfterFunc(m.ctx, cancel)
	defer stop()
	if !input.Request.Deadline.IsZero() {
		var deadlineCancel context.CancelFunc
		callCtx, deadlineCancel = context.WithDeadline(callCtx, input.Request.Deadline)
		defer deadlineCancel()
	}
	if len(input.Request.Args) == 0 {
		input.Request.Args = json.RawMessage(`{}`)
	}
	body, err := json.Marshal(envelope.RequestBody{Name: input.Request.Name, Args: input.Request.Args, IdempotencyKey: input.Request.IdempotencyKey})
	if err != nil || len(body) > envelope.MaxBodyBytes {
		result.Err = errs.New(errs.InvalidInput, "node_body_invalid", "节点调用body必须是最多1MiB的有效JSON")
		return
	}
	if err := callCtx.Err(); err != nil {
		result.Err = errs.New(errs.Timeout, "node_deadline_exceeded", "节点调用在发送前已超过期限")
		return
	}
	if channel == nil {
		channel, err = m.connectionFor(callCtx, input.Target, operationTraffic(input.Request.Name))
	} else {
		m.mu.Lock()
		err = m.trustedLocked(channel)
		if err == nil && !m.allowed(input.Target, channel.SocketPath().Route, operationTraffic(input.Request.Name)) {
			err = blockedTraffic()
		}
		m.mu.Unlock()
	}
	if err != nil {
		result.Err = errs.Normalize(err)
		return
	}
	deadline, _ := callCtx.Deadline()
	frame := envelope.Message{Version: envelope.Version, Type: envelope.Request, ID: ids.NewMessage(), Op: id, From: m.node, To: input.Target, Principal: principal.ID, Deadline: deadline, Body: body}
	response, err := channel.Call(callCtx, frame, risk)
	if err != nil {
		result.Err = errs.Normalize(err)
		return
	}
	if !response.OK {
		public := response.Error
		result.Err = &errs.Error{Code: public.Code, Reason: public.Reason, Message: public.Message, Op: id, Target: public.Target, Retryable: public.Retryable, SideEffect: public.SideEffect, Details: public.Details, NextActions: public.NextActions}
		return
	}
	if len(response.Data) > 0 {
		decoder := json.NewDecoder(bytes.NewReader(response.Data))
		decoder.UseNumber()
		if err := decoder.Decode(&result.Data); err != nil {
			result.Err = errs.New(errs.UnknownOutcome, "node_result_invalid", "节点结果格式无效，请查询原操作状态")
			result.Err.SideEffect = errs.SideEffectPossible
		}
	}
	m.wakeSync()
	return
}

// revoke 仅关闭指定节点的活动连接；信任与委托已在调用前持久撤销。
func (m *nodeChannels) revoke(node string) {
	m.mu.Lock()
	var links []*peer.Channel
	for channel := range m.active {
		if channel.Session().Node == node {
			links = append(links, channel)
		}
	}
	delete(m.outbound, node)
	m.mu.Unlock()
	for _, channel := range links {
		_ = channel.Close()
	}
}

// 仅为显式要求保活的工作机维持出站连接。断线后重新走双向身份校验。
func (m *nodeChannels) keepConnected(node string) {
	defer m.workers.Done()
	delay := time.Second
	for m.ctx.Err() == nil {
		ctx, cancel := context.WithTimeout(m.ctx, 10*time.Second)
		ch, err := m.connectionContext(ctx, node)
		cancel()
		if err == nil {
			delay = time.Second
			select {
			case <-m.ctx.Done():
				return
			case <-ch.Done():
			}
		}
		select {
		case <-m.ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = min(30*time.Second, 2*delay)
	}
}
