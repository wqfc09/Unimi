package envelope_test

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/envelope"
	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/contract/ids"
)

func TestEveryMessageRoundTrip(t *testing.T) {
	now := time.Date(2026, 11, 2, 10, 0, 5, 0, time.UTC)
	public := errs.New(errs.Precondition, "not_ready", "未就绪").Public()
	cases := []struct {
		kind envelope.Type
		body any
	}{
		{envelope.Hello, envelope.HelloBody{Node: "node_pc", Pubkey: "public", Contract: "1", Features: []string{"sync"}, Now: now.UnixMilli(), NonceB: "b", Sig: "signature"}},
		{envelope.Welcome, envelope.WelcomeBody{Node: "node_mac", Pubkey: "public", Contract: "1", Features: []string{"sync"}, Now: now.UnixMilli(), NonceA: "a", SigOverNonceB: "sig-b"}},
		{envelope.Proof, envelope.ProofBody{SigOverNonceA: "sig-a"}},
		{envelope.Request, envelope.RequestBody{Name: "fs.read", Args: json.RawMessage(`{"path":"unimi://PC/myapp/a.go"}`), IdempotencyKey: "key"}},
		{envelope.Response, envelope.ResponseBody{OK: true, Data: json.RawMessage(`{"text":"ok"}`)}},
		{envelope.Response, envelope.ResponseBody{OK: false, Error: &public}},
		{envelope.Event, event.Event{ID: ids.NewEvent(), Type: event.WorkspaceUpdated, At: now, Node: "node_pc", Op: ids.NewOp(), Resource: "ws_myapp", Seq: 1, Data: json.RawMessage(`{"version":1}`)}},
		{envelope.Stream, envelope.StreamBody{Stream: "output", Cursor: "1", Chunk: json.RawMessage(`"你好"`), EOF: true}},
		{envelope.Ack, envelope.AckBody{Events: []envelope.AckEvent{{SourceNode: "node_pc", ResourceID: "ws_myapp", AppliedSeq: 1}}}},
		{envelope.Ping, envelope.EmptyBody{}},
		{envelope.Pong, envelope.EmptyBody{}},
	}
	for _, tt := range cases {
		t.Run(string(tt.kind), func(t *testing.T) {
			body, err := json.Marshal(tt.body)
			if err != nil {
				t.Fatal(err)
			}
			sent := envelope.Message{Version: envelope.Version, Type: tt.kind, ID: ids.NewMessage(), Op: ids.NewOp(), Parent: ids.NewOp(), From: "node_mac", To: "node_pc", Principal: string(ids.NewPrincipal()), Deadline: now, ReplyTo: ids.NewMessage(), Body: body}
			data, err := json.Marshal(sent)
			if err != nil {
				t.Fatal(err)
			}
			var got envelope.Message
			if err = json.Unmarshal(data, &got); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, sent) {
				t.Fatalf("信封变化：%s", data)
			}
			dst := reflect.New(reflect.TypeOf(tt.body))
			if err = json.Unmarshal(got.Body, dst.Interface()); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(dst.Elem().Interface(), tt.body) {
				t.Fatalf("载荷变化：%s", body)
			}
		})
	}
}
func TestSyncRoundTripAndUnknownFields(t *testing.T) {
	now := time.Date(2026, 11, 2, 10, 0, 5, 0, time.UTC)
	cases := []struct {
		name string
		body any
	}{
		{envelope.SyncSummary, envelope.Summary{Node: "node_pc", At: now, Versions: map[string]int64{"ws_myapp": 42}, PeersHealth: map[string]envelope.PeerHealth{"node_mac": {State: "online", LastSeen: now}}}},
		{envelope.SyncPull, envelope.Pull{ResourceIDs: []string{"ws_myapp"}, Since: map[string]int64{"ws_myapp": 41}}},
		{envelope.SyncResync, envelope.Resync{ResourceID: "ws_myapp"}},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			b, err := json.Marshal(tt.body)
			if err != nil {
				t.Fatal(err)
			}
			req := envelope.RequestBody{Name: tt.name, Args: b}
			wire, err := json.Marshal(req)
			if err != nil {
				t.Fatal(err)
			}
			var got envelope.RequestBody
			if err = json.Unmarshal(wire, &got); err != nil {
				t.Fatal(err)
			}
			dst := reflect.New(reflect.TypeOf(tt.body))
			if err = json.Unmarshal(got.Args, dst.Interface()); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(dst.Elem().Interface(), tt.body) {
				t.Fatalf("同步载荷变化：%s", wire)
			}
		})
	}
	var hello envelope.HelloBody
	if err := json.Unmarshal([]byte(`{"node":"node_pc","now":1793613605000,"future":true}`), &hello); err != nil {
		t.Fatal(err)
	}
	if hello.Now != 1793613605000 {
		t.Fatal("握手毫秒时间丢失")
	}
}
