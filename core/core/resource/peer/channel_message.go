package peer

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/wqfc09/unimi/core/contract/envelope"
	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
)

func invalidChannelMessage() *errs.Error {
	return errs.New(errs.InvalidInput, "node_message_invalid", "节点信封字段或消息类型无效")
}
func validChannelID(value string, kind ids.Kind) bool {
	got, _, err := ids.Parse(value)
	return err == nil && got == kind
}
func validateChannelMessage(message envelope.Message, from, to string) error {
	if message.Version != envelope.Version || message.From != from || message.To != to || from == to || !validChannelID(string(message.ID), ids.KindMessage) || len(message.Body) > envelope.MaxBodyBytes || !json.Valid(message.Body) {
		return invalidChannelMessage()
	}
	if message.Parent != "" && !validChannelID(string(message.Parent), ids.KindOp) {
		return invalidChannelMessage()
	}
	switch message.Type {
	case envelope.Event:
		if message.Op != "" || message.Parent != "" || message.Principal != "" || !message.Deadline.IsZero() || message.ReplyTo != "" {
			return invalidChannelMessage()
		}
		var item event.Event
		if json.Unmarshal(message.Body, &item) != nil || item.Node != message.From || item.Resource == "" || item.Seq < 1 || item.Signature == nil {
			return invalidChannelMessage()
		}
		if item.Signature.Domain != event.SignatureDomain || item.Signature.Algorithm != event.SignatureAlgorithm || item.Signature.KeyID == "" {
			return invalidChannelMessage()
		}
		if _, err := item.SigningBytes(); err != nil {
			return invalidChannelMessage()
		}
		signature, err := base64.StdEncoding.Strict().DecodeString(item.Signature.Signature)
		if err != nil || len(signature) != ed25519.SignatureSize {
			return invalidChannelMessage()
		}
	case envelope.Ack:
		if message.Op != "" || message.Parent != "" || message.Principal != "" || !message.Deadline.IsZero() || message.ReplyTo != "" {
			return invalidChannelMessage()
		}
		var ack envelope.AckBody
		if json.Unmarshal(message.Body, &ack) != nil || len(ack.Events) == 0 && len(ack.Streams) == 0 {
			return invalidChannelMessage()
		}
		if len(ack.Streams) > 0 {
			return errs.New(errs.Precondition, "node_feature_unavailable", "当前通道未实现流确认")
		}
	case envelope.Request, envelope.Response:
		if !validChannelID(string(message.Op), ids.KindOp) || !validChannelID(message.Principal, ids.KindPrincipal) || message.Deadline.IsZero() {
			return invalidChannelMessage()
		}
		if message.Type == envelope.Request {
			if message.ReplyTo != "" {
				return invalidChannelMessage()
			}
			var request envelope.RequestBody
			if json.Unmarshal(message.Body, &request) != nil || request.Name == "" || len(request.Args) == 0 || !json.Valid(request.Args) {
				return invalidChannelMessage()
			}
			if strings.HasPrefix(request.Name, "sync.") && request.Name != envelope.SyncSummary && request.Name != envelope.SyncPull && request.Name != envelope.SyncResync {
				return errs.New(errs.Precondition, "node_feature_unavailable", "未知节点同步操作")
			}
		} else {
			if !validChannelID(string(message.ReplyTo), ids.KindMessage) {
				return invalidChannelMessage()
			}
			var response envelope.ResponseBody
			if json.Unmarshal(message.Body, &response) != nil || response.OK && response.Error != nil || !response.OK && (response.Error == nil || len(response.Data) > 0) {
				return invalidChannelMessage()
			}
			if response.Error != nil && response.Error.Op != message.Op {
				return invalidChannelMessage()
			}
		}
	case envelope.Ping, envelope.Pong:
		if message.Op != "" || message.Parent != "" || message.Principal != "" || !message.Deadline.IsZero() {
			return invalidChannelMessage()
		}
		if message.Type == envelope.Ping && message.ReplyTo != "" || message.Type == envelope.Pong && !validChannelID(string(message.ReplyTo), ids.KindMessage) {
			return invalidChannelMessage()
		}
		if len(bytes.TrimSpace(message.Body)) == 0 || bytes.TrimSpace(message.Body)[0] != '{' {
			return invalidChannelMessage()
		}
	default:
		return errs.New(errs.Precondition, "node_feature_unavailable", "当前通道未实现该消息类型")
	}
	return nil
}

type channelRequest struct {
	message envelope.Message
	expires time.Time
}

func (m *Channels) recordMessage(message envelope.Message) (*channelRequest, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	for key, entry := range m.requests {
		if !now.Before(entry.expires) {
			delete(m.requests, key)
		}
	}
	key := message.From + ":" + string(message.ID)
	if previous, ok := m.requests[key]; ok {
		before, after := previous.message, message
		same := before.Version == after.Version && before.Type == after.Type && before.Op == after.Op && before.Parent == after.Parent && before.To == after.To && before.Principal == after.Principal && before.Deadline.Equal(after.Deadline) && before.ReplyTo == after.ReplyTo
		if !same {
			return nil, false, errs.New(errs.Conflict, "node_message_id_conflict", "同一消息ID被用于不同信封")
		}
		return previous, false, nil
	}
	// 去重只保留信封定位字段；参数和业务响应不进入十分钟结果缓存。
	message.Body = nil
	entry := &channelRequest{message: message, expires: now.Add(replayTTL)}
	m.requests[key] = entry
	return entry, true, nil
}
func (c *Channel) checkPeer(ctx context.Context) error {
	public, err := c.manager.handshakes.trust.PublicKey(ctx, c.session.Node)
	if err != nil {
		return err
	}
	if public != c.session.PublicKey {
		return errs.New(errs.PermissionDenied, "node_key_mismatch", "已连接节点公钥发生冲突")
	}
	return nil
}
func (c *Channel) serveRequest(message envelope.Message, fresh bool) {
	ctx, cancel := context.WithDeadline(c.ctx, message.Deadline)
	defer cancel()
	var requestBody envelope.RequestBody
	if err := json.Unmarshal(message.Body, &requestBody); err != nil {
		c.stop(invalidChannelMessage())
		return
	}
	var principal authz.Principal
	var err error
	if requestBody.Name == envelope.SyncSummary || requestBody.Name == envelope.SyncPull || requestBody.Name == envelope.SyncResync {
		principal, err = c.manager.handshakes.trust.SyncPrincipal(c.ctx, c.session.Node, c.session.PublicKey, message.Principal)
	} else {
		principal, err = c.manager.handshakes.trust.Principal(c.ctx, c.session.Node, c.session.PublicKey, message.Principal)
	}
	if err != nil {
		// 身份或代表权限撤销后，先尽力返回拒绝，再断开连接。
		response := channelResponse(message, op.Result{Op: message.Op, Err: errs.Normalize(err)})
		_ = c.send(response)
		c.stop(err)
		return
	}
	if !fresh {
		failure := errs.New(errs.UnknownOutcome, "node_message_already_received", "消息已经接收，请查询原操作状态")
		failure.Op = message.Op
		failure.SideEffect = errs.SideEffectPossible
		failure.NextActions = []op.Suggestion{{Op: "op.status", Args: map[string]any{"op": string(message.Op)}, Why: "按原操作ID查询目标执行状态"}}
		if err := c.send(channelResponse(message, op.Result{Op: message.Op, Err: failure})); err != nil {
			c.stop(err)
		}
		return
	}
	var result op.Result
	if !time.Now().Before(message.Deadline) {
		result = op.Result{Op: message.Op, Err: errs.New(errs.Timeout, "request_deadline_exceeded", "目标节点接收时请求已过期")}
	} else {
		request := op.Request{Name: requestBody.Name, Args: requestBody.Args, IdempotencyKey: requestBody.IdempotencyKey, Deadline: message.Deadline}
		result = c.manager.dispatch(authz.WithPrincipal(ctx, principal), message, request)
	}
	if err := c.send(channelResponse(message, result)); err != nil {
		c.stop(err)
	}
}

func (c *Channel) serveEvent(message envelope.Message) {
	var item event.Event
	if err := json.Unmarshal(message.Body, &item); err != nil {
		c.stop(invalidChannelMessage())
		return
	}
	if !c.manager.eventTypeEnabled(item.Type) || !c.manager.eventTypeNegotiated(c.session, item.Type) {
		c.stop(errs.New(errs.Precondition, "node_feature_unavailable", "当前通道未协商该事件能力"))
		return
	}
	handler := c.manager.eventHandler()
	if handler == nil {
		c.stop(errs.New(errs.Unavailable, "node_event_handler_unavailable", "节点事件接收器尚未接入"))
		return
	}
	ack, err := handler(c.ctx, item)
	if err != nil {
		if errors.Is(err, ErrEventNoAck) {
			return
		}
		// Apply failures deliberately produce no ACK. The sender will retry after
		// reconnect or a subsequent sync.pull.
		return
	}
	if err := c.send(newMessage(envelope.Ack, c.manager.handshakes.card.Node, c.session.Node, "", ack)); err != nil {
		c.stop(err)
	}
}
func channelResponse(request envelope.Message, result op.Result) envelope.Message {
	var body envelope.ResponseBody
	if result.Err != nil {
		public := result.Err.Public()
		public.Op = request.Op
		body.Error = &public
	} else {
		data, err := json.Marshal(result.Data)
		if err != nil {
			failure := errs.New(errs.UnknownOutcome, "node_result_encoding", "目标操作已返回，但结果无法编码，请查询原操作状态")
			failure.SideEffect = errs.SideEffectPossible
			public := failure.Public()
			public.Op = request.Op
			body.Error = &public
		} else {
			body.OK = true
			body.Data = data
		}
	}
	response := newMessage(envelope.Response, request.To, request.From, request.ID, body)
	response.Op = request.Op
	response.Parent = request.Parent
	response.Principal = request.Principal
	response.Deadline = request.Deadline
	if len(response.Body) > envelope.MaxBodyBytes {
		failure := errs.New(errs.UnknownOutcome, "node_result_too_large", "目标结果超过1MiB，请查询原操作状态并使用独立资源传输")
		failure.SideEffect = errs.SideEffectPossible
		public := failure.Public()
		public.Op = request.Op
		response.Body, _ = json.Marshal(envelope.ResponseBody{Error: &public})
	}
	return response
}
