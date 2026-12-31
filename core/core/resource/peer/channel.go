package peer

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"slices"
	"strings"
	"sync"

	"github.com/wqfc09/unimi/core/contract/envelope"
	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/contract/op"
	transportrole "github.com/wqfc09/unimi/core/contract/roles/transport"
	"github.com/wqfc09/unimi/core/core/authz/nodekey"
	"github.com/wqfc09/unimi/core/core/framing/ws"
	"github.com/wqfc09/unimi/core/core/store"
	coresync "github.com/wqfc09/unimi/core/core/sync"
)

// ChannelDispatch 必须调用目标节点的完整Dispatcher，并将信封Op作为目标操作ID。
// ctx已绑定目标节点读取出的用户权限与经过互验的ViaNode，不能使用请求参数重建身份。
type ChannelDispatch func(context.Context, envelope.Message, op.Request) op.Result

// ChannelEventHandler receives a wire event and returns an ACK only
// after the Core projection transaction has committed.
type ChannelEventHandler func(context.Context, event.Event) (envelope.AckBody, error)

var ErrEventNoAck = errors.New("event was not applied; no acknowledgement")

// Channels 属于一个Core进程，复用握手重放窗口及十分钟消息去重窗口。
// event/ack 与 sync 请求沿用同一字节信封；事件语义由 SetEventHandler 接入 Core。
type Channels struct {
	sshEnabled bool
	sshAccept  func(context.Context, string) (net.Conn, error)
	state      *store.Store
	handshakes *Handshakes
	dispatch   ChannelDispatch
	mu         sync.Mutex
	requests   map[string]*channelRequest
	event      ChannelEventHandler
	ack        func(context.Context, envelope.AckBody)
	transfer   func(context.Context, transportrole.TransferFrame) error
	seen       func(context.Context, string)
	sync       bool
	eventTypes map[string]struct{}
}

// SetTransferHandler wires the provider byte-stream receiver. Frames arrive
// only after the existing TLS and node-signature handshake, so this does not
// create a second authentication path. The handler owns offer binding,
// sequence checks, digest/size validation and receipt publication.
func (m *Channels) SetTransferHandler(handler func(context.Context, transportrole.TransferFrame) error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.transfer = handler
	m.refreshFeaturesLocked()
}

func (m *Channels) transferHandler() func(context.Context, transportrole.TransferFrame) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.transfer
}

type peerContextKey struct{}
type peerMessageTypeKey struct{}

// PeerFromContext returns the authenticated remote node for an ACK callback.
func PeerFromContext(ctx context.Context) string {
	peer, _ := ctx.Value(peerContextKey{}).(string)
	return peer
}

// PeerMessageType identifies the authenticated inbound frame in a seen hook.
// Applications can defer event health updates until projection commits.
func PeerMessageType(ctx context.Context) envelope.Type {
	messageType, _ := ctx.Value(peerMessageTypeKey{}).(envelope.Type)
	return messageType
}

// SetEventHandler wires the Core event receiver after channel construction.
// A nil handler leaves event messages rejected with a local processing error.
func (m *Channels) SetEventHandler(handler ChannelEventHandler) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.event = handler
	m.refreshFeaturesLocked()
}

// SetEventConsumer wires the Core continuity/verification receiver and makes
// successful apply the only path that produces an event ACK.
func (m *Channels) SetEventConsumer(receiver *coresync.Consumer, apply coresync.ApplyEventFunc) {
	if receiver == nil || apply == nil {
		m.SetEventHandler(nil)
		return
	}
	m.SetEventHandler(func(ctx context.Context, item event.Event) (envelope.AckBody, error) {
		result, err := receiver.Receive(ctx, item, apply)
		if err != nil {
			return envelope.AckBody{}, err
		}
		if result.Ack == nil {
			return envelope.AckBody{}, ErrEventNoAck
		}
		return *result.Ack, nil
	})
}

// SetEventTypes gates event advertisement and send/receive to resource types
// that have a real projection adapter. An empty list keeps compatibility for
// transports that install their own generic event handler. Set it before Dial;
// changing it does not mutate existing Session features, so callers must close
// and reconnect established channels before the new capability takes effect.
func (m *Channels) SetEventTypes(types ...string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(types) == 0 {
		m.eventTypes = nil
	} else {
		m.eventTypes = make(map[string]struct{}, len(types))
		for _, typ := range types {
			m.eventTypes[typ] = struct{}{}
		}
	}
	m.refreshFeaturesLocked()
}

// EnableSync explicitly enables the three node-only sync operations on this
// channel manager. The default is disabled even though req/res is available.
func (m *Channels) EnableSync() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sync = true
	m.refreshFeaturesLocked()
}

// SetAckHandler optionally delivers event ACKs to a sender-side Core sync
// state machine. The transport does not interpret or persist ACKs itself; the
// application must provide durable remote-applied state before wiring this.
func (m *Channels) SetAckHandler(handler func(context.Context, envelope.AckBody)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ack = handler
}

// SetPeerSeenHandler receives the authenticated remote node for every valid
// inbound frame, including ping/pong health traffic. Persistence remains an
// application concern so the transport cannot create sync_peer rows.
func (m *Channels) SetPeerSeenHandler(handler func(context.Context, string)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.seen = handler
}

func (m *Channels) eventHandler() ChannelEventHandler {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.event
}

func (m *Channels) eventTypeEnabled(typ string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.eventTypes) == 0 {
		return true
	}
	_, ok := m.eventTypes[typ]
	return ok
}

func (m *Channels) featureEnabled(session Session, kind envelope.Type) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if kind == envelope.Event || kind == envelope.Ack {
		return m.event != nil && slices.Contains(session.Features, "event")
	}
	return m.sync && slices.Contains(session.Features, "sync")
}

// eventTypeNegotiated is strict only when this side configured an explicit
// event adapter list. Generic transports with no list retain compatibility;
// app-level T10 channels advertise each adapted event type in the handshake.
func (m *Channels) eventTypeNegotiated(session Session, typ string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	typed := false
	for _, feature := range session.Features {
		if strings.HasPrefix(feature, "event:") {
			typed = true
			if feature == "event:"+typ {
				return true
			}
		}
	}
	// No typed feature means the peer uses the generic event capability.
	return !typed
}

func (m *Channels) refreshFeaturesLocked() {
	features := make([]string, 0, 3+len(m.eventTypes))
	if m.event != nil {
		features = append(features, "event")
		for typ := range m.eventTypes {
			features = append(features, "event:"+typ)
		}
	}
	if m.sync {
		features = append(features, "sync")
	}
	if m.sshEnabled {
		features = append(features, sshFeature)
	}
	if m.transfer != nil {
		features = append(features, "transfer")
	}
	m.handshakes.mu.Lock()
	m.handshakes.features = canonicalFeatures(features)
	m.handshakes.mu.Unlock()
}

func (m *Channels) transferEnabled(session Session) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.transfer != nil && slices.Contains(session.Features, "transfer")
}

func (m *Channels) ackHandler() func(context.Context, envelope.AckBody) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ack
}

func (m *Channels) peerSeenHandler() func(context.Context, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.seen
}

func NewChannels(state *store.Store, card Card, key *nodekey.Key, dispatch ChannelDispatch) (*Channels, error) {
	if state == nil || dispatch == nil {
		return nil, errs.New(errs.InvalidInput, "channel_config_invalid", "节点通道需要状态库与目标Dispatcher")
	}
	handshakes, err := NewHandshakes(card, key, NewTrust(state), "1", nil)
	if err != nil {
		return nil, err
	}
	return &Channels{state: state, handshakes: handshakes, dispatch: dispatch, requests: make(map[string]*channelRequest)}, nil
}

// Handler 仅供使用本节点密钥的TLS1.3服务器挂载；onConnect接管已完成互验的连接。
// HTTP Server的Shutdown不管理已升级连接，调用方必须显式关闭onConnect收到的Channel。
func (m *Channels) Handler(onConnect func(*Channel)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || r.TLS.Version < tls.VersionTLS13 || onConnect == nil {
			http.Error(w, "node_channel_rejected", http.StatusBadRequest)
			return
		}
		conn, err := ws.Accept(w, r, nil)
		if err != nil {
			return
		}
		conn.SetReadLimit(peerReadLimit)
		ctx, cancel := context.WithTimeout(r.Context(), handshakeTTL)
		defer cancel()
		message, err := readChannelMessage(ctx, conn)
		if err != nil {
			_ = conn.CloseNow()
			return
		}
		handshake, welcome, err := m.handshakes.AcceptHello(ctx, message)
		if err != nil {
			_ = conn.CloseNow()
			return
		}
		if err = writeChannelMessage(ctx, conn, welcome); err != nil {
			_ = conn.CloseNow()
			return
		}
		proof, err := readChannelMessage(ctx, conn)
		if err != nil {
			_ = conn.CloseNow()
			return
		}
		session, err := handshake.AcceptProof(ctx, proof)
		if err != nil {
			_ = conn.CloseNow()
			return
		}
		// 请求ctx在HTTP Handler返回时会取消，升级后的连接拥有独立生命周期。
		local, _ := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
		socket := SocketPath{Remote: r.RemoteAddr}
		if local != nil {
			socket.Local = local.String()
		}
		channel := m.newChannel(context.WithoutCancel(r.Context()), conn, session, socket)
		onConnect(channel)
	})
}

// Dial connects to a wss address and binds the channel lifetime to ctx.
func (m *Channels) Dial(ctx context.Context, address, node string) (*Channel, error) {
	return m.DialWithLifetime(ctx, ctx, address, node)
}

// DialWithRoute applies the Core-selected route's transport properties. A
// relayed route cannot prove the endpoint's node certificate, so certificate
// pinning is intentionally skipped and the signed node handshake remains the
// authority. Direct routes retain the existing certificate pin.
func (m *Channels) DialWithRoute(ctx context.Context, address, node string, properties transportrole.Properties) (*Channel, error) {
	return m.connect(ctx, ctx, address, node, properties, nil, address, nil)
}

// DialWithLifetime bounds the handshake separately from the resulting channel.
// Scheduler probes use this so a short per-peer timeout cannot cancel a healthy
// connection that should be reused across cycles.
func (m *Channels) DialWithLifetime(connectCtx, lifetimeCtx context.Context, address, node string) (*Channel, error) {
	return m.DialVia(connectCtx, lifetimeCtx, address, node, nil)
}

// DialVia 使用配置中已校验的显式代理，节点仍需通过 TLS 公钥和签名双重校验。
func (m *Channels) DialVia(connectCtx, lifetimeCtx context.Context, address, node string, proxy *url.URL) (*Channel, error) {
	return m.DialEndpoint(connectCtx, lifetimeCtx, address, node, proxy, address, nil)
}

// SocketPath 记录已握手的实际套接字。经代理时 Remote 是代理地址。
type SocketPath struct{ Route, Local, Remote string }

func (c *Channel) SocketPath() SocketPath { return c.socket }

// DialEndpoint 在地址解析完成后保留原始配置的线路，并可绑定 LAN 网卡。
func (m *Channels) DialEndpoint(connectCtx, lifetimeCtx context.Context, address, node string, proxy *url.URL, route string, dialer *net.Dialer) (*Channel, error) {
	return m.connect(connectCtx, lifetimeCtx, address, node, transportrole.Properties{}, proxy, route, dialer)
}

func (m *Channels) connect(connectCtx, lifetimeCtx context.Context, address, node string, properties transportrole.Properties, proxy *url.URL, route string, dialer *net.Dialer) (*Channel, error) {
	u, err := url.Parse(address)
	if err != nil || u.Scheme != "wss" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errs.New(errs.InvalidInput, "channel_address_invalid", "节点通道需要无用户信息、查询串和片段的wss地址")
	}
	var public string
	if !properties.Relayed {
		public, err = m.handshakes.trust.PublicKey(connectCtx, node)
		if err != nil {
			return nil, err
		}
	}
	transport := nodeTransport(proxy)
	if dialer != nil {
		transport.DialContext = dialer.DialContext
	}
	socket := SocketPath{Route: route}
	connectCtx = httptrace.WithClientTrace(connectCtx, &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
		socket.Local = info.Conn.LocalAddr().String()
		socket.Remote = info.Conn.RemoteAddr().String()
	}})
	transport.TLSClientConfig = &tls.Config{
		MinVersion: tls.VersionTLS13,
		// 固定节点公钥替代公共CA与主机名认证，TLS仍验证私钥持有证明。
		InsecureSkipVerify: true,
		VerifyConnection: func(connection tls.ConnectionState) error {
			if properties.Relayed {
				return nil
			}
			if len(connection.PeerCertificates) > 0 {
				if key, ok := connection.PeerCertificates[0].PublicKey.(ed25519.PublicKey); ok && "ed25519:"+base64.StdEncoding.EncodeToString(key) == public {
					return nil
				}
			}
			return errs.New(errs.PermissionDenied, "node_tls_pin_mismatch", "TLS节点公钥与信任记录不匹配")
		},
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	setup, cancel := context.WithTimeout(connectCtx, handshakeTTL)
	defer cancel()
	conn, response, err := ws.Dial(setup, address, &ws.DialOptions{HTTPClient: client})
	if err != nil {
		if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
		var pin *errs.Error
		if errors.As(err, &pin) && pin.Reason == "node_tls_pin_mismatch" {
			return nil, pin
		}
		return nil, errs.New(errs.Unavailable, "channel_connect_failed", "节点TLS WebSocket连接失败")
	}
	conn.SetReadLimit(peerReadLimit)
	handshake, hello, err := m.handshakes.Start(setup, node)
	if err == nil {
		err = writeChannelMessage(setup, conn, hello)
	}
	var welcome envelope.Message
	if err == nil {
		welcome, err = readChannelMessage(setup, conn)
	}
	var proof envelope.Message
	var session Session
	if err == nil {
		proof, session, err = handshake.AcceptWelcome(setup, welcome)
	}
	if err == nil {
		err = writeChannelMessage(setup, conn, proof)
	}
	if err != nil {
		_ = conn.CloseNow()
		return nil, err
	}
	return m.newChannel(lifetimeCtx, conn, session, socket), nil
}
