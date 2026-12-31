package peer

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/wqfc09/unimi/core/contract/envelope"
	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	transportrole "github.com/wqfc09/unimi/core/contract/roles/transport"
	"github.com/wqfc09/unimi/core/core/framing/ws"
)

// Wire额外空间只容纳固定信封元数据；业务body仍严格限制为1MiB。
const channelWireLimit = envelope.MaxBodyBytes + (16 << 10)

// 节点通道也承载 16 MiB 的二进制快照分块。WebSocket 的读取上限必须覆盖
// 分块、transfer_id 和二进制帧头，否则发送端虽然能编码分块，接收端会先因
// ReadLimit 把连接断掉。
const peerReadLimit = transportrole.MaxTransferChunk + 14 + transportrole.MaxTransferIDLength

type channelPending struct {
	request  envelope.Message
	response chan envelope.Message
}

// SendError preserves whether a wire write was attempted. A failed write can
// be ambiguous after bytes reached the socket, so callers retain sent
// evidence in that case and retry from the durable cursor.
type SendError struct {
	Err       error
	Attempted bool
}

func (e *SendError) Error() string { return e.Err.Error() }
func (e *SendError) Unwrap() error { return e.Err }

func SendAttempted(err error) bool {
	var sendErr *SendError
	return errors.As(err, &sendErr) && sendErr.Attempted
}

// Channel 是已完成TLS与签名互验的双向连接，同一连接允许并行调用。
// 只有内部readLoop读取WebSocket；成熟库负责并发写入和控制帧。
type Channel struct {
	socket   SocketPath
	manager  *Channels
	conn     *ws.Conn
	session  Session
	ctx      context.Context
	cancel   context.CancelFunc
	done     chan struct{}
	once     sync.Once
	mu       sync.Mutex
	failure  error
	ssh      map[string]*sshFlow
	pending  map[ids.MessageID]*channelPending
	lastSeen time.Time
}

func (m *Channels) newChannel(ctx context.Context, conn *ws.Conn, session Session, socket SocketPath) *Channel {
	ctx, cancel := context.WithCancel(ctx)
	c := &Channel{socket: socket, manager: m, conn: conn, session: session, ctx: ctx, cancel: cancel, done: make(chan struct{}), pending: make(map[ids.MessageID]*channelPending), lastSeen: time.Now()}
	c.ctx = context.WithValue(c.ctx, channelContextKey{}, c)
	go c.readLoop()
	go c.heartbeat()
	return c
}

type channelContextKey struct{}

// TransferChannel 取出本次请求和二进制帧共享的已认证连接，不能切换到同节点的另一条连接。
func TransferChannel(ctx context.Context) *Channel {
	c, _ := ctx.Value(channelContextKey{}).(*Channel)
	return c
}

// Session 返回握手事实的副本，features不包含未实现的扩展。
func (c *Channel) Session() Session {
	session := c.session
	session.Features = append([]string{}, session.Features...)
	return session
}
func (c *Channel) Done() <-chan struct{} { return c.done }
func (c *Channel) Err() error            { c.mu.Lock(); defer c.mu.Unlock(); return c.failure }
func (c *Channel) Close() error {
	c.stop(errs.New(errs.Cancelled, "channel_closed", "节点连接已关闭"))
	return nil
}
func (c *Channel) stop(err error) {
	c.once.Do(func() {
		c.mu.Lock()
		c.failure = err
		c.mu.Unlock()
		c.cancel()
		_ = c.conn.CloseNow()
		close(c.done)
	})
}

// Call 发送一条现有req信封。risk来自调用方已知操作定义，仅用于失联结果分类。
// 写入尝试后失联或超时返回unknown_outcome，绝不自动重发。
func (c *Channel) Call(ctx context.Context, message envelope.Message, risk op.Risk) (envelope.ResponseBody, error) {
	if err := validateChannelMessage(message, c.manager.handshakes.card.Node, c.session.Node); err != nil {
		return envelope.ResponseBody{}, err
	}
	if message.Type != envelope.Request {
		return envelope.ResponseBody{}, invalidChannelMessage()
	}
	var requestBody envelope.RequestBody
	if err := json.Unmarshal(message.Body, &requestBody); err != nil {
		return envelope.ResponseBody{}, invalidChannelMessage()
	}
	if strings.HasPrefix(requestBody.Name, "sync.") && !c.manager.featureEnabled(c.session, envelope.Request) {
		return envelope.ResponseBody{}, errs.New(errs.Precondition, "node_feature_unavailable", "当前通道未启用节点同步")
	}
	switch risk {
	case op.RiskRead, op.RiskWrite, op.RiskExec, op.RiskAdmin, op.RiskExternal, op.RiskDestructive:
	default:
		return envelope.ResponseBody{}, errs.New(errs.InvalidInput, "request_risk_required", "发送请求需要明确操作风险")
	}
	if err := ctx.Err(); err != nil {
		return envelope.ResponseBody{}, errs.New(errs.Cancelled, "request_cancelled", "发送前请求已取消")
	}
	if !time.Now().Before(message.Deadline) {
		return envelope.ResponseBody{}, errs.New(errs.Timeout, "request_deadline_exceeded", "发送前请求期限已到")
	}
	if err := c.checkPeer(ctx); err != nil {
		c.stop(err)
		return envelope.ResponseBody{}, err
	}
	ctx, cancel := context.WithDeadline(ctx, message.Deadline)
	defer cancel()
	pending := &channelPending{request: retainMessage(message), response: make(chan envelope.Message, 1)}
	c.mu.Lock()
	if _, exists := c.pending[message.ID]; exists {
		c.mu.Unlock()
		return envelope.ResponseBody{}, errs.New(errs.Conflict, "request_id_in_use", "该消息ID已有待应答请求")
	}
	c.pending[message.ID] = pending
	c.mu.Unlock()
	defer func() { c.mu.Lock(); delete(c.pending, message.ID); c.mu.Unlock() }()
	select {
	case <-c.done:
		return envelope.ResponseBody{}, c.lostRequest(message, risk, false)
	default:
	}
	if err := writeChannelMessage(ctx, c.conn, message); err != nil {
		c.stop(errs.New(errs.Unavailable, "channel_write_failed", "节点连接写入失败"))
		return envelope.ResponseBody{}, c.lostRequest(message, risk, true)
	}
	var response envelope.Message
	select {
	case response = <-pending.response:
	case <-ctx.Done():
		return envelope.ResponseBody{}, c.lostRequest(message, risk, true)
	case <-c.done:
		select {
		case response = <-pending.response:
		default:
			return envelope.ResponseBody{}, c.lostRequest(message, risk, true)
		}
	}
	var body envelope.ResponseBody
	if err := json.Unmarshal(response.Body, &body); err != nil {
		return envelope.ResponseBody{}, invalidChannelMessage()
	}
	return body, nil
}

// SendEvent sends one already-signed resource event over a negotiated event
// channel. The receiver is responsible for durable verification, projection,
// and acknowledgement; this method only writes the wire message.
func (c *Channel) SendEvent(ctx context.Context, item event.Event) error {
	if c == nil || c.manager == nil {
		return errs.New(errs.InvalidInput, "channel_required", "节点事件发送需要有效连接")
	}
	if !c.manager.featureEnabled(c.session, envelope.Event) || !c.manager.eventTypeNegotiated(c.session, item.Type) {
		return errs.New(errs.Precondition, "node_feature_unavailable", "当前通道未协商该事件能力")
	}
	if !c.manager.eventTypeEnabled(item.Type) {
		return errs.New(errs.Precondition, "node_capability_unavailable", "当前节点未适配该资源事件")
	}
	message := newMessage(envelope.Event, c.manager.handshakes.card.Node, c.session.Node, "", item)
	if err := validateChannelMessage(message, c.manager.handshakes.card.Node, c.session.Node); err != nil {
		return err
	}
	return c.sendContext(ctx, message)
}

// SendAck emits an application-level acknowledgement after a pulled event was
// applied. It never changes sender state; the application persists ACKs.
func (c *Channel) SendAck(ctx context.Context, ack envelope.AckBody) error {
	if c == nil || c.manager == nil || !c.manager.featureEnabled(c.session, envelope.Ack) {
		return errs.New(errs.Precondition, "node_feature_unavailable", "当前通道未启用事件确认")
	}
	message := newMessage(envelope.Ack, c.manager.handshakes.card.Node, c.session.Node, "", ack)
	if err := validateChannelMessage(message, c.manager.handshakes.card.Node, c.session.Node); err != nil {
		return err
	}
	return c.sendContext(ctx, message)
}

// SendTransferFrame sends one binary provider frame over the authenticated
// channel. Offer binding and ordering remain the receiver/provider's job;
// this method only enforces the frame encoding and channel lifetime.
func (c *Channel) SendTransferFrame(ctx context.Context, frame transportrole.TransferFrame) error {
	if c == nil || c.manager == nil {
		return errs.New(errs.InvalidInput, "channel_required", "节点传输帧需要有效连接")
	}
	if !c.manager.transferEnabled(c.session) {
		return errs.New(errs.Precondition, "node_feature_unavailable", "当前节点通道未协商传输能力")
	}
	data, err := frame.MarshalBinary()
	if err != nil {
		return errs.New(errs.InvalidInput, "transfer_frame_invalid", "节点传输帧格式无效")
	}
	if err := c.checkPeer(ctx); err != nil {
		return err
	}
	if err := c.conn.Write(ctx, ws.MessageBinary, data); err != nil {
		return errs.Wrap(err, errs.Unavailable, "channel_write_failed", "节点传输帧写入失败")
	}
	return nil
}

// CallSync invokes one of the three node-only synchronization operations.
// The principal is still carried in the signed channel envelope so the
// target can apply its normal node-entry identity checks. No general remote
// operation is exposed by this helper.
func (c *Channel) CallSync(ctx context.Context, principal, name string, args any) (envelope.ResponseBody, error) {
	switch name {
	case envelope.SyncSummary, envelope.SyncPull, envelope.SyncResync:
	default:
		return envelope.ResponseBody{}, errs.New(errs.InvalidInput, "sync_operation_invalid", "节点同步调用只能使用已登记的sync操作")
	}
	if principal == "" {
		return envelope.ResponseBody{}, errs.New(errs.InvalidInput, "sync_principal_required", "节点同步调用需要来源主体")
	}
	argsJSON := json.RawMessage(`{}`)
	if args != nil {
		var err error
		argsJSON, err = json.Marshal(args)
		if err != nil {
			return envelope.ResponseBody{}, err
		}
	}
	body, err := json.Marshal(envelope.RequestBody{Name: name, Args: argsJSON})
	if err != nil {
		return envelope.ResponseBody{}, err
	}
	deadline := time.Now().Add(10 * time.Second)
	message := newMessage(envelope.Request, c.manager.handshakes.card.Node, c.session.Node, "", envelope.RequestBody{Name: name, Args: argsJSON})
	message.Op = ids.NewOp()
	message.Principal = principal
	message.Deadline = deadline
	// Marshal once above to enforce the same body limit before Call performs
	// any network write. The second marshal is kept in newMessage for the
	// canonical RequestBody shape.
	if len(body) > envelope.MaxBodyBytes {
		return envelope.ResponseBody{}, errs.New(errs.InvalidInput, "node_body_invalid", "节点同步调用body超过大小限制")
	}
	return c.Call(ctx, message, op.RiskRead)
}

// CallSnapshotFetch sends the narrow source-side snapshot.fetch operation.
// It reuses the authenticated channel and ordinary node authorization; no
// provider path, secret, lease, or other transport credential crosses the
// envelope.
func (c *Channel) CallSnapshotFetch(ctx context.Context, principal string, in transportrole.SnapshotFetchRequest) (transportrole.SnapshotFetchReceipt, error) {
	return c.CallBoundSnapshotFetch(ctx, principal, in, ids.NewOp())
}

// CallBoundSnapshotFetch 允许目标在发出请求前按操作编号登记接收者。
func (c *Channel) CallBoundSnapshotFetch(ctx context.Context, principal string, in transportrole.SnapshotFetchRequest, operation ids.OpID) (transportrole.SnapshotFetchReceipt, error) {
	if err := in.Validate(); err != nil {
		return transportrole.SnapshotFetchReceipt{}, errs.New(errs.InvalidInput, "snapshot_fetch_request_invalid", "跨节点快照请求必须使用完整的逻辑引用")
	}
	if principal == "" {
		return transportrole.SnapshotFetchReceipt{}, errs.New(errs.InvalidInput, "snapshot_fetch_principal_required", "快照获取需要来源主体")
	}
	if strings.TrimSpace(principal) != principal {
		return transportrole.SnapshotFetchReceipt{}, errs.New(errs.InvalidInput, "snapshot_fetch_principal_invalid", "快照获取来源主体格式无效")
	}
	if kind, _, err := ids.Parse(principal); err != nil || kind != ids.KindPrincipal {
		return transportrole.SnapshotFetchReceipt{}, errs.New(errs.InvalidInput, "snapshot_fetch_principal_invalid", "快照获取来源主体格式无效")
	}
	if c == nil || c.manager == nil {
		return transportrole.SnapshotFetchReceipt{}, errs.New(errs.InvalidInput, "channel_required", "快照获取需要有效节点连接")
	}
	if in.SourceNode != c.session.Node || in.TargetNode != c.manager.handshakes.card.Node {
		return transportrole.SnapshotFetchReceipt{}, errs.New(errs.Precondition, "snapshot_fetch_peer_mismatch", "快照请求的来源或目标与已认证节点连接不一致")
	}
	args, err := json.Marshal(in)
	if err != nil {
		return transportrole.SnapshotFetchReceipt{}, errs.New(errs.InvalidInput, "snapshot_fetch_request_invalid", "跨节点快照请求无法编码")
	}
	deadline := time.Now().Add(10 * time.Second)
	if requested, ok := ctx.Deadline(); ok {
		deadline = requested
	}
	message := newMessage(envelope.Request, c.manager.handshakes.card.Node, c.session.Node, "", envelope.RequestBody{Name: envelope.SnapshotFetch, Args: args})
	message.Op = operation
	message.Principal = principal
	message.Deadline = deadline
	response, err := c.Call(ctx, message, op.RiskWrite)
	if err != nil {
		return transportrole.SnapshotFetchReceipt{}, err
	}
	if !response.OK {
		if response.Error == nil {
			return transportrole.SnapshotFetchReceipt{}, errs.New(errs.Unavailable, "snapshot_fetch_failed", "来源节点未返回快照回执")
		}
		public := response.Error
		return transportrole.SnapshotFetchReceipt{}, &errs.Error{Code: public.Code, Reason: public.Reason, Message: public.Message, Op: message.Op, Target: public.Target, Retryable: public.Retryable, SideEffect: public.SideEffect, Details: public.Details, NextActions: public.NextActions}
	}
	var receipt transportrole.SnapshotFetchReceipt
	if len(response.Data) == 0 || json.Unmarshal(response.Data, &receipt) != nil {
		failure := errs.New(errs.UnknownOutcome, "snapshot_fetch_receipt_invalid", "来源节点返回的快照回执格式无效")
		failure.SideEffect = errs.SideEffectPossible
		return transportrole.SnapshotFetchReceipt{}, failure
	}
	if err := receipt.ValidateFor(in); err != nil {
		failure := errs.New(errs.UnknownOutcome, "snapshot_fetch_receipt_invalid", "来源节点返回的快照回执与请求不一致")
		failure.SideEffect = errs.SideEffectPossible
		return transportrole.SnapshotFetchReceipt{}, failure
	}
	return receipt, nil
}

func (c *Channel) lostRequest(message envelope.Message, risk op.Risk, attempted bool) *errs.Error {
	failure := errs.New(errs.Unavailable, "node_channel_lost", "节点连接结束，尚未收到操作回执")
	if attempted && risk != op.RiskRead {
		failure = errs.New(errs.UnknownOutcome, "node_request_unknown", "请求可能已执行，请使用原操作ID查询结果，不可直接重发")
		failure.SideEffect = errs.SideEffectPossible
		failure.NextActions = []op.Suggestion{{Op: "op.status", Args: map[string]any{"op": string(message.Op)}, Why: "查询原操作的目标执行结果"}}
	}
	failure.Op = message.Op
	return failure
}

func readChannelMessage(ctx context.Context, conn *ws.Conn) (envelope.Message, error) {
	kind, data, err := conn.Read(ctx)
	if err != nil {
		return envelope.Message{}, err
	}
	var message envelope.Message
	if kind != ws.MessageText || len(data) > channelWireLimit || json.Unmarshal(data, &message) != nil || len(message.Body) > envelope.MaxBodyBytes {
		return envelope.Message{}, invalidChannelMessage()
	}
	return message, nil
}
func writeChannelMessage(ctx context.Context, conn *ws.Conn, message envelope.Message) error {
	if len(message.Body) > envelope.MaxBodyBytes {
		return invalidChannelMessage()
	}
	data, err := json.Marshal(message)
	if err != nil || len(data) > channelWireLimit {
		return invalidChannelMessage()
	}
	return conn.Write(ctx, ws.MessageText, data)
}

func (c *Channel) readLoop() {
	for {
		kind, data, err := c.conn.Read(c.ctx)
		if err != nil {
			c.stop(errs.New(errs.Unavailable, "node_channel_ended", "节点连接结束或收到无效消息"))
			return
		}
		if kind == ws.MessageBinary {
			if len(data) > 0 && data[0] == sshMarker {
				if err := c.receiveSSH(data[1:]); err != nil {
					c.stop(err)
					return
				}
				continue
			}
			frame, frameErr := transportrole.ParseTransferFrame(data)
			if frameErr != nil {
				c.stop(errs.New(errs.InvalidInput, "transfer_frame_invalid", "节点传输帧格式无效"))
				return
			}
			handler := c.manager.transferHandler()
			if handler == nil {
				c.stop(errs.New(errs.Unavailable, "snapshot_transfer_unavailable", "节点尚未接入快照传输处理器"))
				return
			}
			if err := c.checkPeer(c.ctx); err != nil {
				c.stop(err)
				return
			}
			if err := handler(c.ctx, frame); err != nil {
				c.stop(errs.Wrap(err, errs.UnknownOutcome, "snapshot_transfer_failed", "节点快照传输处理失败"))
				return
			}
			continue
		}
		if kind != ws.MessageText || len(data) > channelWireLimit {
			c.stop(invalidChannelMessage())
			return
		}
		var message envelope.Message
		if json.Unmarshal(data, &message) != nil || len(message.Body) > envelope.MaxBodyBytes {
			c.stop(invalidChannelMessage())
			return
		}
		if err = validateChannelMessage(message, c.session.Node, c.manager.handshakes.card.Node); err != nil {
			c.stop(err)
			return
		}
		if (message.Type == envelope.Event || message.Type == envelope.Ack) && !c.manager.featureEnabled(c.session, message.Type) {
			c.stop(errs.New(errs.Precondition, "node_feature_unavailable", "当前通道未启用事件同步"))
			return
		}
		if message.Type == envelope.Request {
			var requestBody envelope.RequestBody
			if json.Unmarshal(message.Body, &requestBody) != nil {
				c.stop(invalidChannelMessage())
				return
			}
			if strings.HasPrefix(requestBody.Name, "sync.") && !c.manager.featureEnabled(c.session, envelope.Request) {
				c.stop(errs.New(errs.Precondition, "node_feature_unavailable", "当前通道未启用节点同步"))
				return
			}
		}
		if err = c.checkPeer(c.ctx); err != nil {
			c.stop(err)
			return
		}
		if seen := c.manager.peerSeenHandler(); seen != nil {
			seen(context.WithValue(c.ctx, peerMessageTypeKey{}, message.Type), c.session.Node)
		}
		c.mu.Lock()
		c.lastSeen = time.Now()
		c.mu.Unlock()
		fresh := true
		// Event IDs are replayed through the durable source/resource/sequence
		// cursor, not the ten-minute operation-message cache.
		if message.Type != envelope.Event && message.Type != envelope.Ack {
			_, fresh, err = c.manager.recordMessage(message)
			if err != nil {
				c.stop(err)
				return
			}
		}
		switch message.Type {
		case envelope.Request:
			go c.serveRequest(message, fresh)
		case envelope.Response:
			c.mu.Lock()
			pending := c.pending[message.ReplyTo]
			c.mu.Unlock()
			// 已超时请求的迟到回执只丢弃，不污染同连接的其他调用。
			if pending == nil {
				continue
			}
			original := pending.request
			if message.Op != original.Op || message.Parent != original.Parent || message.Principal != original.Principal || !message.Deadline.Equal(original.Deadline) {
				c.stop(invalidChannelMessage())
				return
			}
			select {
			case pending.response <- message:
			default:
			}
		case envelope.Ping:
			if fresh {
				pong := newMessage(envelope.Pong, c.manager.handshakes.card.Node, c.session.Node, message.ID, envelope.EmptyBody{})
				if err := c.send(pong); err != nil {
					c.stop(err)
					return
				}
			}
		case envelope.Pong:
		case envelope.Event:
			go c.serveEvent(message)
		case envelope.Ack:
			var ack envelope.AckBody
			if err := json.Unmarshal(message.Body, &ack); err != nil {
				c.stop(invalidChannelMessage())
				return
			}
			handler := c.manager.ackHandler()
			if handler == nil {
				c.stop(errs.New(errs.Unavailable, "node_ack_handler_unavailable", "节点事件确认接收器尚未接入"))
				return
			}
			handler(context.WithValue(c.ctx, peerContextKey{}, c.session.Node), ack)
		}
	}
}

func (c *Channel) send(message envelope.Message) error {
	return c.sendContext(c.ctx, message)
}

func (c *Channel) sendContext(parent context.Context, message envelope.Message) error {
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return &SendError{Err: err, Attempted: false}
	}
	if err := writeChannelMessage(ctx, c.conn, message); err != nil {
		return &SendError{Err: err, Attempted: true}
	}
	return nil
}
func (c *Channel) heartbeat() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-c.ctx.Done():
			c.stop(errs.New(errs.Cancelled, "channel_context_ended", "节点连接上下文已结束"))
			return
		case <-ticker.C:
			c.mu.Lock()
			idle := time.Since(c.lastSeen)
			c.mu.Unlock()
			if err := c.checkPeer(c.ctx); err != nil {
				c.stop(err)
				return
			}
			if idle >= 90*time.Second {
				c.stop(errs.New(errs.Timeout, "channel_heartbeat_timeout", "节点保活已超时"))
				return
			}
			if err := c.send(newMessage(envelope.Ping, c.manager.handshakes.card.Node, c.session.Node, "", envelope.EmptyBody{})); err != nil {
				c.stop(err)
				return
			}
		}
	}
}
