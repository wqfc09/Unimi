package peer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/wqfc09/unimi/core/contract/envelope"
	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	transportrole "github.com/wqfc09/unimi/core/contract/roles/transport"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/dispatch"
	"github.com/wqfc09/unimi/core/core/obs"
	coresync "github.com/wqfc09/unimi/core/core/sync"
)

const channelPrincipal = "prn_01ARZ3NDEKTSV4RRFFQ69G5FAV"

type channelInput struct {
	Workspace string `json:"workspace"`
	Value     string `json:"value"`
}
type channelFixture struct {
	fixture
	hub      *Channels
	policy   *authz.Delegations
	counter  atomic.Int64
	incoming chan *Channel
	server   *httptest.Server
	drop     atomic.Bool
	active   atomic.Pointer[Channel]
}

func setupChannel(t *testing.T, name string) *channelFixture {
	t.Helper()
	f := &channelFixture{fixture: setup(t, name, channelPrincipal), incoming: make(chan *Channel, 8)}
	f.policy = authz.NewDelegations(f.state, f.card.Node)
	_, err := f.state.DB().Exec(`INSERT INTO res_workspace(id,label,path_name,kind,authority_node,source_kind,source_path,state,created_at) VALUES('ws_channel','channel','channel','plain',?,'local','/fixture','active',0)`, f.card.Node)
	if err != nil {
		t.Fatal(err)
	}
	recorder := obs.New(f.state.DB(), slog.New(slog.NewJSONHandler(io.Discard, nil)))
	dispatcher := dispatch.New(f.state.DB(), recorder, f.card.Node, f.policy)
	for _, risk := range []op.Risk{op.RiskRead, op.RiskWrite} {
		risk := risk
		err = dispatcher.Register("channel-test", op.Def{Name: "channel." + string(risk), Summary: "真实节点通道测试", Risk: risk, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Input: channelInput{}, Resource: func(input any) []string { return []string{input.(channelInput).Workspace} }, Handler: func(ctx context.Context, input any, _ host.WorkHandle) (any, error) {
			p := authz.Identity(ctx)
			if p.ID != channelPrincipal || p.ViaNode == "" || p.Client != "" {
				return nil, errs.New(errs.Internal, "channel_identity_wrong", "通道未绑定目标身份")
			}
			f.counter.Add(1)
			if f.drop.Load() && risk == op.RiskWrite {
				_ = f.active.Load().Close()
			}
			return input.(channelInput).Value, nil
		}})
		if err != nil {
			t.Fatal(err)
		}
	}
	f.hub, err = NewChannels(f.state, f.card, f.key, func(ctx context.Context, message envelope.Message, request op.Request) op.Result {
		return dispatcher.CallFromNode(ctx, message.Op, message.Parent, request)
	})
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := f.key.TLSCertificate()
	if err != nil {
		t.Fatal(err)
	}
	f.server = httptest.NewUnstartedServer(f.hub.Handler(func(channel *Channel) { f.active.Store(channel); f.incoming <- channel }))
	f.server.TLS = &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{certificate}}
	f.server.StartTLS()
	t.Cleanup(func() {
		if c := f.active.Load(); c != nil {
			_ = c.Close()
		}
		f.server.Close()
	})
	return f
}
func trustChannels(t *testing.T, a, b *channelFixture) {
	t.Helper()
	for _, pair := range [][2]*channelFixture{{a, b}, {b, a}} {
		self, remote := pair[0], pair[1]
		if err := self.state.WithTx(self.ctx, func(ctx context.Context, tx *sql.Tx) error { return saveTrust(ctx, tx, remote.card) }); err != nil {
			t.Fatal(err)
		}
		owner := authz.WithPrincipal(self.ctx, authz.Principal{ID: channelPrincipal, Access: authz.Access{Owner: true}})
		if _, err := self.policy.Set(owner, authz.DelegationSetInput{DelegateNode: remote.card.Node, Principal: channelPrincipal, Allow: []string{"read", "write"}}); err != nil {
			t.Fatal(err)
		}
	}
}
func connectChannel(t *testing.T, a, b *channelFixture) (*Channel, *Channel) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	outbound, err := a.hub.Dial(ctx, strings.Replace(b.server.URL, "https:", "wss:", 1)+"/node", b.card.Node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = outbound.Close() })
	select {
	case inbound := <-b.incoming:
		t.Cleanup(func() { _ = inbound.Close() })
		return outbound, inbound
	case <-time.After(3 * time.Second):
		t.Fatal("inbound handshake did not complete")
		return nil, nil
	}
}
func channelCallMessage(from, to, name, value string) envelope.Message {
	args, _ := json.Marshal(channelInput{Workspace: "ws_channel", Value: value})
	message := newMessage(envelope.Request, from, to, "", envelope.RequestBody{Name: name, Args: args})
	message.Op = ids.NewOp()
	message.Principal = channelPrincipal
	message.Deadline = time.Now().Add(5 * time.Second)
	return message
}
func requireChannelClosed(t *testing.T, c *Channel) {
	t.Helper()
	select {
	case <-c.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("channel did not close")
	}
}

func TestChannelTLSBidirectionalConcurrentAndDeduplicate(t *testing.T) {
	a, b := setupChannel(t, "alpha"), setupChannel(t, "beta")
	trustChannels(t, a, b)
	outbound, inbound := connectChannel(t, a, b)
	if len(outbound.Session().Features) != 0 || outbound.Session().PublicKey != b.card.PublicKey || inbound.Session().PublicKey != a.card.PublicKey {
		t.Fatal("handshake identity/features differ")
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		for _, direction := range []struct {
			channel  *Channel
			from, to string
		}{{outbound, a.card.Node, b.card.Node}, {inbound, b.card.Node, a.card.Node}} {
			direction := direction
			wg.Add(1)
			go func() {
				defer wg.Done()
				message := channelCallMessage(direction.from, direction.to, "channel.read", string(ids.NewMessage()))
				body, err := direction.channel.Call(context.Background(), message, op.RiskRead)
				var sent envelope.RequestBody
				_ = json.Unmarshal(message.Body, &sent)
				var input channelInput
				_ = json.Unmarshal(sent.Args, &input)
				expected, _ := json.Marshal(input.Value)
				if err != nil || !body.OK || string(body.Data) != string(expected) {
					t.Errorf("bidirectional response correlation: %v %+v", err, body)
				}
			}()
		}
	}
	wg.Wait()
	if a.counter.Load() != 8 || b.counter.Load() != 8 {
		t.Fatal("parallel requests lost or repeated")
	}
	message := channelCallMessage(a.card.Node, b.card.Node, "channel.write", "once")
	first, err := outbound.Call(context.Background(), message, op.RiskWrite)
	if err != nil || !first.OK {
		t.Fatal(err, first)
	}
	second, err := outbound.Call(context.Background(), message, op.RiskWrite)
	if err != nil || second.OK || second.Error == nil || second.Error.Reason != "node_message_already_received" {
		t.Fatal("duplicate did not return original-operation lookup", err, second)
	}
	if b.counter.Load() != 9 {
		t.Fatal("duplicate executed more than once")
	}
	var logged int
	if err := b.state.DB().QueryRow(`SELECT count(*) FROM op_log WHERE id=? AND via_node=? AND principal=?`, message.Op, a.card.Node, channelPrincipal).Scan(&logged); err != nil || logged != 1 {
		t.Fatal("target did not preserve envelope operation identity", err)
	}
	// 新连接仍共用进程的十分钟消息窗口。
	another, _ := connectChannel(t, a, b)
	replay, err := another.Call(context.Background(), message, op.RiskWrite)
	if err != nil || replay.OK || replay.Error == nil || replay.Error.Reason != "node_message_already_received" || b.counter.Load() != 9 {
		t.Fatal("reconnect duplicate re-executed", err, replay)
	}
	pulse := newMessage(envelope.Ping, a.card.Node, b.card.Node, "", envelope.EmptyBody{})
	if err := outbound.send(pulse); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for {
		a.hub.mu.Lock()
		found := false
		for _, seen := range a.hub.requests {
			if seen.message.Type == envelope.Pong && seen.message.ReplyTo == pulse.ID {
				found = true
			}
		}
		a.hub.mu.Unlock()
		if found {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("envelope pong not received")
		}
		time.Sleep(time.Millisecond)
	}
	owner := authz.WithPrincipal(b.ctx, authz.Principal{ID: channelPrincipal, Access: authz.Access{Owner: true}})
	if err := b.policy.Reset(owner, authz.DelegationTargetInput{DelegateNode: a.card.Node, Principal: channelPrincipal}); err != nil {
		t.Fatal(err)
	}
	revokedReplay, err := outbound.Call(a.ctx, message, op.RiskWrite)
	if err == nil && revokedReplay.OK {
		t.Fatal("duplicate bypassed revoked representative")
	}
	requireChannelClosed(t, inbound)
	if b.counter.Load() != 9 {
		t.Fatal("revoked duplicate executed")
	}

}

func TestChannelAuthenticatedTransferFramesReachHandler(t *testing.T) {
	a, b := setupChannel(t, "ta"), setupChannel(t, "tb")
	trustChannels(t, a, b)
	received := make(chan transportrole.TransferFrame, 2)
	a.hub.SetTransferHandler(func(context.Context, transportrole.TransferFrame) error { return nil })
	b.hub.SetTransferHandler(func(_ context.Context, frame transportrole.TransferFrame) error {
		received <- frame
		return nil
	})
	outbound, _ := connectChannel(t, a, b)
	frame := transportrole.TransferFrame{TransferID: "tr_fixture", Kind: transportrole.TransferFrameChunk, Seq: 4, Payload: []byte("fixture")}
	if err := outbound.SendTransferFrame(context.Background(), frame); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-received:
		if got.Kind != frame.Kind || got.Seq != frame.Seq || string(got.Payload) != string(frame.Payload) {
			t.Fatalf("received frame mismatch: %+v", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("transfer frame did not reach authenticated handler")
	}
	if err := outbound.SendTransferFrame(context.Background(), transportrole.TransferFrame{TransferID: frame.TransferID, Kind: transportrole.TransferFrameEOF}); err != nil {
		t.Fatal(err)
	}
}

func TestChannelAuthenticatedTransferFrameSupportsMaxChunk(t *testing.T) {
	a, b := setupChannel(t, "largea"), setupChannel(t, "largeb")
	trustChannels(t, a, b)
	received := make(chan int, 1)
	a.hub.SetTransferHandler(func(context.Context, transportrole.TransferFrame) error { return nil })
	b.hub.SetTransferHandler(func(_ context.Context, frame transportrole.TransferFrame) error {
		received <- len(frame.Payload)
		return nil
	})
	outbound, _ := connectChannel(t, a, b)
	payload := bytes.Repeat([]byte{0x5a}, transportrole.MaxTransferChunk)
	if err := outbound.SendTransferFrame(context.Background(), transportrole.TransferFrame{TransferID: "tr_large", Kind: transportrole.TransferFrameChunk, Payload: payload}); err != nil {
		t.Fatal(err)
	}
	select {
	case size := <-received:
		if size != len(payload) {
			t.Fatalf("received payload size=%d want=%d", size, len(payload))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("maximum transfer chunk did not reach authenticated handler")
	}
}

func TestChannelTransferFixtureOfferSequenceAndDigest(t *testing.T) {
	a, b := setupChannel(t, "oa"), setupChannel(t, "ob")
	trustChannels(t, a, b)
	type offer struct {
		TransferID string `json:"transfer_id"`
		SizeBytes  int    `json:"size_bytes"`
		Digest     string `json:"digest_sha256"`
	}
	expected := []byte("fixture")
	digest := sha256.Sum256(expected)
	gotOffer := make(chan bool, 1)
	var state offer
	var data []byte
	a.hub.SetTransferHandler(func(context.Context, transportrole.TransferFrame) error { return nil })
	b.hub.SetTransferHandler(func(_ context.Context, frame transportrole.TransferFrame) error {
		switch frame.Kind {
		case transportrole.TransferFrameOffer:
			if err := json.Unmarshal(frame.Payload, &state); err != nil {
				return err
			}
		case transportrole.TransferFrameChunk:
			if frame.Seq != 0 {
				return errs.New(errs.InvalidInput, "transfer_sequence_invalid", "fixture sequence")
			}
			data = append(data, frame.Payload...)
		case transportrole.TransferFrameEOF:
			gotOffer <- state.TransferID == "tr_fixture" && state.SizeBytes == len(data) && state.Digest == hex.EncodeToString(digest[:]) && string(data) == string(expected)
		}
		return nil
	})
	outbound, _ := connectChannel(t, a, b)
	offerBytes, _ := json.Marshal(offer{TransferID: "tr_fixture", SizeBytes: len(expected), Digest: hex.EncodeToString(digest[:])})
	for _, frame := range []transportrole.TransferFrame{{TransferID: "tr_fixture", Kind: transportrole.TransferFrameOffer, Payload: offerBytes}, {TransferID: "tr_fixture", Kind: transportrole.TransferFrameChunk, Seq: 0, Payload: expected}, {TransferID: "tr_fixture", Kind: transportrole.TransferFrameEOF, Seq: 1}} {
		if err := outbound.SendTransferFrame(context.Background(), frame); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case ok := <-gotOffer:
		if !ok {
			t.Fatal("fixture offer/sequence/digest validation failed")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("fixture transfer did not reach EOF")
	}
}

func TestChannelTransferFrameRequiresHandlerAndRejectsInvalidFrame(t *testing.T) {
	a, b := setupChannel(t, "na"), setupChannel(t, "nb")
	trustChannels(t, a, b)
	outbound, _ := connectChannel(t, a, b)
	if err := outbound.SendTransferFrame(context.Background(), transportrole.TransferFrame{Kind: transportrole.TransferFrameChunk, Seq: 1, Payload: []byte("x")}); err == nil || errs.Normalize(err).Reason != "node_feature_unavailable" {
		t.Fatalf("unnegotiated transfer unexpectedly accepted: %v", err)
	}
	if err := outbound.SendTransferFrame(context.Background(), transportrole.TransferFrame{TransferID: "tr_fixture", Kind: 0}); err == nil {
		t.Fatal("invalid transfer frame accepted by sender")
	}
}

func TestChannelTrustDelegationAndRevocation(t *testing.T) {
	a, b, c := setupChannel(t, "alpha"), setupChannel(t, "beta"), setupChannel(t, "gamma")
	trustChannels(t, a, b)
	// TLS使用目标信任公钥；固定错误公钥在发送Hello前就拒绝。
	if _, err := a.state.DB().Exec(`UPDATE res_node SET pubkey=? WHERE id=?`, c.card.PublicKey, b.card.Node); err != nil {
		t.Fatal(err)
	}
	if channel, err := a.hub.Dial(a.ctx, strings.Replace(b.server.URL, "https:", "wss:", 1), b.card.Node); err == nil {
		_ = channel.Close()
		t.Fatal("wrong TLS pin accepted")
	}
	if _, err := a.state.DB().Exec(`UPDATE res_node SET pubkey=? WHERE id=?`, b.card.PublicKey, b.card.Node); err != nil {
		t.Fatal(err)
	}
	// 加入端认识目标，目标不认识来源；TLS成功后签名握手仍拒绝。
	if err := c.state.WithTx(c.ctx, func(ctx context.Context, tx *sql.Tx) error { return saveTrust(ctx, tx, b.card) }); err != nil {
		t.Fatal(err)
	}
	if channel, err := c.hub.Dial(c.ctx, strings.Replace(b.server.URL, "https:", "wss:", 1), b.card.Node); err == nil {
		_ = channel.Close()
		t.Fatal("unknown signed peer accepted")
	}
	outbound, inbound := connectChannel(t, a, b)
	owner := authz.WithPrincipal(b.ctx, authz.Principal{ID: channelPrincipal, Access: authz.Access{Owner: true}})
	if _, err := b.policy.Set(owner, authz.DelegationSetInput{DelegateNode: a.card.Node, Principal: channelPrincipal, Workspace: "ws_channel", Allow: []string{"read"}}); err != nil {
		t.Fatal(err)
	}
	denied, err := outbound.Call(a.ctx, channelCallMessage(a.card.Node, b.card.Node, "channel.write", "denied"), op.RiskWrite)
	if err != nil || denied.OK || denied.Error == nil || denied.Error.Code != errs.PermissionDenied || b.counter.Load() != 0 {
		t.Fatal("Dispatcher project policy bypassed", err, denied)
	}
	forged := channelCallMessage(a.card.Node, b.card.Node, "channel.read", "forged")
	forged.Principal = string(ids.NewPrincipal())
	if _, err := b.state.DB().Exec(`INSERT INTO authz_principal(id,label,is_owner,created_at) VALUES(?,'other',1,0)`, forged.Principal); err != nil {
		t.Fatal(err)
	}
	response, err := outbound.Call(a.ctx, forged, op.RiskRead)
	if err == nil && response.OK {
		t.Fatal("unrepresented principal accepted")
	}
	requireChannelClosed(t, inbound)
	if b.counter.Load() != 0 {
		t.Fatal("forged identity reached operation")
	}
	outbound, inbound = connectChannel(t, a, b)
	if _, err := b.policy.Set(owner, authz.DelegationSetInput{DelegateNode: a.card.Node, Principal: channelPrincipal, Allow: []string{}}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.policy.Set(owner, authz.DelegationSetInput{DelegateNode: a.card.Node, Principal: channelPrincipal, Workspace: "ws_channel", Allow: []string{}}); err != nil {
		t.Fatal(err)
	}
	response, err = outbound.Call(a.ctx, channelCallMessage(a.card.Node, b.card.Node, "channel.read", "revoked"), op.RiskRead)
	if err == nil && response.OK {
		t.Fatal("revoked representative accepted")
	}
	requireChannelClosed(t, inbound)
	if b.counter.Load() != 0 {
		t.Fatal("revocation reached operation")
	}
	outbound, inbound = connectChannel(t, a, b)
	if _, err := b.state.DB().Exec(`UPDATE res_node SET state='revoked' WHERE id=?`, a.card.Node); err != nil {
		t.Fatal(err)
	}
	response, err = outbound.Call(a.ctx, channelCallMessage(a.card.Node, b.card.Node, "channel.read", "node-revoked"), op.RiskRead)
	if err == nil && response.OK {
		t.Fatal("revoked node accepted")
	}
	requireChannelClosed(t, inbound)
}

func TestChannelWriteDisconnectAndMessageBoundaries(t *testing.T) {
	a, b := setupChannel(t, "alpha"), setupChannel(t, "beta")
	trustChannels(t, a, b)
	outbound, _ := connectChannel(t, a, b)
	bad := channelCallMessage(a.card.Node, b.card.Node, "channel.read", "oversize")
	bad.Body = json.RawMessage(`{"name":"channel.read","args":{"workspace":"ws_channel","value":"` + strings.Repeat("x", envelope.MaxBodyBytes) + `"}}`)
	if _, err := outbound.Call(a.ctx, bad, op.RiskRead); err == nil {
		t.Fatal("oversize body accepted")
	}
	bad = channelCallMessage(a.card.Node, b.card.Node, "sync.summary", "unsupported")
	if _, err := outbound.Call(a.ctx, bad, op.RiskRead); err == nil {
		t.Fatal("sync request accepted while feature is disabled")
	}
	bad = channelCallMessage(a.card.Node, b.card.Node, "channel.read", "expired")
	bad.Deadline = time.Now().Add(-time.Second)
	if _, err := outbound.Call(a.ctx, bad, op.RiskRead); err == nil || errs.Normalize(err).Code != errs.Timeout {
		t.Fatal("expired request accepted", err)
	}
	b.drop.Store(true)
	message := channelCallMessage(a.card.Node, b.card.Node, "channel.write", "executed-before-loss")
	_, err := outbound.Call(a.ctx, message, op.RiskWrite)
	if err == nil || errs.Normalize(err).Code != errs.UnknownOutcome || errs.Normalize(err).SideEffect != errs.SideEffectPossible || errs.Normalize(err).Op != message.Op {
		t.Fatal("write loss not unknown", err)
	}
	if b.counter.Load() != 1 {
		t.Fatal("write replayed or never executed")
	}
	requireChannelClosed(t, outbound)
	b.drop.Store(false)
	fresh, remote := connectChannel(t, a, b)
	// 绕过发送边界模拟损坏网络对端，接收方必须在Dispatcher前断开。
	bad = channelCallMessage(a.card.Node, b.card.Node, "channel.read", "bad-from")
	bad.From = "node_forged"
	if err := writeChannelMessage(a.ctx, fresh.conn, bad); err != nil {
		t.Fatal(err)
	}
	requireChannelClosed(t, remote)
	if b.counter.Load() != 1 {
		t.Fatal("invalid from reached operation")
	}

	fresh, remote = connectChannel(t, a, b)
	bad = channelCallMessage(a.card.Node, b.card.Node, "channel.read", "oversize")
	bad.Body = json.RawMessage(`{"name":"channel.read","args":{"workspace":"ws_channel","value":"` + strings.Repeat("x", envelope.MaxBodyBytes) + `"}}`)
	wire, _ := json.Marshal(bad)
	_ = fresh.conn.Write(a.ctx, websocket.MessageText, wire)
	requireChannelClosed(t, remote)
	if b.counter.Load() != 1 {
		t.Fatal("oversize network body reached operation")
	}

	encodedFailure := channelResponse(message, op.Result{Op: message.Op, Data: strings.Repeat("x", envelope.MaxBodyBytes)})
	var response envelope.ResponseBody
	if err := json.Unmarshal(encodedFailure.Body, &response); err != nil || response.OK || response.Error == nil || response.Error.Code != errs.UnknownOutcome || response.Error.SideEffect != errs.SideEffectPossible {
		t.Fatal("oversize result hid possible execution", err, response)
	}
}

func TestChannelSyncRequiresNegotiatedFeature(t *testing.T) {
	a, b := setupChannel(t, "alpha"), setupChannel(t, "beta")
	trustChannels(t, a, b)
	// Local enablement alone must not authorize a peer that did not advertise
	// the same feature during the signed handshake.
	a.hub.EnableSync()
	outbound, inbound := connectChannel(t, a, b)
	if len(outbound.Session().Features) != 0 || len(inbound.Session().Features) != 0 {
		t.Fatalf("unilateral sync feature was negotiated: outbound=%v inbound=%v", outbound.Session().Features, inbound.Session().Features)
	}
	if _, err := outbound.Call(a.ctx, channelCallMessage(a.card.Node, b.card.Node, envelope.SyncSummary, "unilateral"), op.RiskRead); err == nil || errs.Normalize(err).Reason != "node_feature_unavailable" {
		t.Fatalf("unilateral sync request was accepted: %v", err)
	}
	_ = outbound.Close()
	_ = inbound.Close()

	// Both sides must opt in before a sync feature appears in the session.
	a, b = setupChannel(t, "alphaboth"), setupChannel(t, "betaboth")
	trustChannels(t, a, b)
	a.hub.EnableSync()
	b.hub.EnableSync()
	outbound, inbound = connectChannel(t, a, b)
	if !slices.Contains(outbound.Session().Features, "sync") || !slices.Contains(inbound.Session().Features, "sync") {
		t.Fatalf("mutual sync feature was not negotiated: outbound=%v inbound=%v", outbound.Session().Features, inbound.Session().Features)
	}
	_ = outbound.Close()
	_ = inbound.Close()
}

func TestChannelDeferredAckHandlerKeepsConnection(t *testing.T) {
	a, b := setupChannel(t, "alphaack"), setupChannel(t, "betaack")
	trustChannels(t, a, b)
	for _, fixture := range []*channelFixture{a, b} {
		fixture.hub.SetEventHandler(func(context.Context, event.Event) (envelope.AckBody, error) {
			return envelope.AckBody{}, ErrEventNoAck
		})
	}
	var received atomic.Bool
	b.hub.SetAckHandler(func(context.Context, envelope.AckBody) { received.Store(true) })
	outbound, inbound := connectChannel(t, a, b)
	ack := envelope.AckBody{Events: []envelope.AckEvent{{SourceNode: a.card.Node, ResourceID: "ws_channel", AppliedSeq: 1}}}
	message := newMessage(envelope.Ack, a.card.Node, b.card.Node, "", ack)
	if err := outbound.send(message); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(time.Second)
	for !received.Load() {
		select {
		case <-deadline:
			t.Fatal("deferred ACK handler was not called")
		case <-time.After(time.Millisecond):
		}
	}
	select {
	case <-outbound.Done():
		t.Fatal("sender connection closed while ACK handling was deferred")
	case <-inbound.Done():
		t.Fatal("receiver connection closed while ACK handling was deferred")
	default:
	}
}

func TestChannelEventSyncLoopbackFixture(t *testing.T) {
	a, b := setupChannel(t, "alphasync"), setupChannel(t, "betasync")
	trustChannels(t, a, b)
	if _, err := b.state.DB().Exec(`CREATE TABLE projection_sync(resource TEXT PRIMARY KEY,value TEXT NOT NULL) STRICT`); err != nil {
		t.Fatal(err)
	}
	receiver, err := coresync.NewConsumer(b.state, "node:"+b.card.Node)
	if err != nil {
		t.Fatal(err)
	}
	var failProjection atomic.Bool
	var applies atomic.Int64
	handlerErrors := make(chan error, 4)
	apply := func(ctx context.Context, tx *sql.Tx, item event.Event) error {
		applies.Add(1)
		if failProjection.Load() {
			return errs.New(errs.Precondition, "projection_failure", "fixture projection failure")
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO projection_sync(resource,value) VALUES(?,?) ON CONFLICT(resource) DO UPDATE SET value=excluded.value`, item.Resource, string(item.Data))
		return err
	}
	a.hub.SetEventHandler(func(context.Context, event.Event) (envelope.AckBody, error) {
		return envelope.AckBody{}, ErrEventNoAck
	})
	b.hub.SetEventHandler(func(ctx context.Context, item event.Event) (envelope.AckBody, error) {
		result, err := receiver.Receive(ctx, item, apply)
		if err != nil {
			handlerErrors <- err
			return envelope.AckBody{}, err
		}
		if result.Ack == nil {
			return envelope.AckBody{}, ErrEventNoAck
		}
		return *result.Ack, nil
	})
	a.hub.EnableSync()
	b.hub.EnableSync()
	acks := make(chan envelope.AckBody, 16)
	a.hub.SetAckHandler(func(_ context.Context, ack envelope.AckBody) { acks <- ack })
	outbound, inbound := connectChannel(t, a, b)
	defer outbound.Close()
	defer inbound.Close()
	if !slices.Contains(outbound.Session().Features, "sync") || !slices.Contains(outbound.Session().Features, "event") {
		t.Fatalf("sync features were not negotiated: %v", outbound.Session().Features)
	}
	emit := func(raw string) event.Event {
		t.Helper()
		if err := a.state.Emit(a.ctx, event.Event{Type: event.WorkspaceUpdated, Resource: "ws_sync", Data: []byte(raw)}); err != nil {
			t.Fatal(err)
		}
		items, err := a.state.Pending(a.ctx, 20)
		if err != nil || len(items) == 0 {
			t.Fatalf("source pending event: len=%d err=%v", len(items), err)
		}
		return items[len(items)-1]
	}
	send := func(item event.Event) {
		t.Helper()
		if err := outbound.send(newMessage(envelope.Event, a.card.Node, b.card.Node, "", item)); err != nil {
			t.Fatal(err)
		}
	}
	waitAck := func(seq int64) {
		t.Helper()
		select {
		case ack := <-acks:
			if len(ack.Events) != 1 || ack.Events[0].AppliedSeq != seq || ack.Events[0].SourceNode != a.card.Node || ack.Events[0].ResourceID != "ws_sync" {
				t.Fatalf("unexpected event ACK: %+v", ack)
			}
		case <-time.After(2 * time.Second):
			select {
			case handlerErr := <-handlerErrors:
				t.Fatalf("event seq %d failed in handler: %v", seq, handlerErr)
			default:
			}
			t.Fatalf("event seq %d was not acknowledged: outbound=%v inbound=%v applies=%d features=%v", seq, outbound.Err(), inbound.Err(), applies.Load(), outbound.Session().Features)
		}
	}
	waitNoAck := func() {
		t.Helper()
		select {
		case ack := <-acks:
			t.Fatalf("unexpected event ACK: %+v", ack)
		case <-time.After(150 * time.Millisecond):
		}
	}
	first := emit(`{"value":"one"}`)
	send(first)
	waitAck(1)
	if applies.Load() != 1 {
		t.Fatalf("first projection count=%d", applies.Load())
	}
	// Same event is a durable sequence duplicate and must not reapply; it
	// re-acknowledges the applied sequence so a lost first ACK can recover.
	send(first)
	waitAck(1)
	if applies.Load() != 1 {
		t.Fatalf("duplicate reapplied projection count=%d", applies.Load())
	}
	second, third := emit(`{"value":"two"}`), emit(`{"value":"three"}`)
	send(third)
	waitNoAck()
	cur, err := b.state.Cursor(b.ctx, "node:"+b.card.Node, a.card.Node, "ws_sync")
	if err != nil || cur.AppliedSeq != 1 || cur.ReceivedSeq != 1 {
		t.Fatalf("gap advanced destination cursor: %+v err=%v", cur, err)
	}
	send(second)
	waitAck(2)
	send(third)
	waitAck(3)
	fourth := emit(`{"value":"four"}`)
	bad := fourth
	bad.Data = []byte(`{"value":"forged"}`)
	send(bad)
	waitNoAck()
	cur, err = b.state.Cursor(b.ctx, "node:"+b.card.Node, a.card.Node, "ws_sync")
	if err != nil || cur.AppliedSeq != 3 || cur.ReceivedSeq != 3 {
		t.Fatalf("bad signature advanced destination cursor: %+v err=%v", cur, err)
	}
	send(fourth)
	waitAck(4)
	fifth := emit(`{"value":"five"}`)
	failProjection.Store(true)
	send(fifth)
	waitNoAck()
	cur, err = b.state.Cursor(b.ctx, "node:"+b.card.Node, a.card.Node, "ws_sync")
	if err != nil || cur.AppliedSeq != 4 || cur.ReceivedSeq != 4 {
		t.Fatalf("failed projection advanced destination cursor: %+v err=%v", cur, err)
	}
	var persisted int
	if err := b.state.DB().QueryRow(`SELECT count(*) FROM outbox WHERE node=? AND resource=? AND seq=?`, a.card.Node, "ws_sync", fifth.Seq).Scan(&persisted); err != nil || persisted != 0 {
		t.Fatalf("failed projection left outbox row: count=%d err=%v", persisted, err)
	}
	failProjection.Store(false)
	send(fifth)
	waitAck(5)
	if applies.Load() != 6 {
		t.Fatalf("projection attempts=%d, want first+2+3+bad+failed+retry=6", applies.Load())
	}
}

func TestTypedEventCapabilityGate(t *testing.T) {
	manager := &Channels{eventTypes: map[string]struct{}{"node.state.changed": {}, "workspace.updated": {}}}
	if !manager.eventTypeNegotiated(Session{Features: []string{"event", "event:node.state.changed", "event:workspace.updated"}}, "node.state.changed") {
		t.Fatal("negotiated event type was rejected")
	}
	if manager.eventTypeNegotiated(Session{Features: []string{"event", "event:node.state.changed", "event:workspace.updated"}}, "workspace.deleted") {
		t.Fatal("unnegotiated event type was accepted")
	}
	if !manager.eventTypeNegotiated(Session{Features: []string{"event", "event:node.state.changed", "event:workspace.updated"}}, "workspace.updated") {
		t.Fatal("second negotiated event type was rejected")
	}
	if !manager.eventTypeNegotiated(Session{Features: []string{"event"}}, "workspace.updated") {
		t.Fatal("legacy generic event capability was rejected")
	}
}
