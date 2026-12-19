package extproto_test

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/contract/extproto"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/manifest"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/contract/roles/runtime"
)

func TestEveryMethodRoundTrip(t *testing.T) {
	now := time.Date(2026, 11, 2, 10, 0, 5, 0, time.UTC)
	operation := ids.NewOp()
	parent := ids.NewOp()
	work := ids.NewWork()
	zero := int64(0)
	total := int64(10)
	public := errs.New(errs.UnknownOutcome, "process_lost", "执行状态待对账").Public()
	caps := runtime.Caps{}
	caps.Turns.Steer = true
	caps.Approvals.NativeModes = []string{"supervised"}
	cases := []struct {
		method string
		params any
		result any
	}{
		{extproto.Handshake, extproto.HandshakeParams{Contract: "1", HostVersion: "0.1.0", Config: json.RawMessage(`{"enabled":true}`)}, extproto.HandshakeResult{Manifest: manifest.Manifest{ID: "echo", Version: "0.1.0", Contract: "1", Kind: manifest.External, Provides: map[string]manifest.Provision{"agent.runtime": {Version: "1"}}, External: &manifest.ExternalConfig{Command: []string{"echo-plugin"}, Transport: "stdio"}}, Operations: []extproto.OperationSchema{{Name: "echo.run", Risk: op.RiskRead, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Input: json.RawMessage(`{"type":"object"}`)}}, Bridge: &extproto.BridgeInfo{Version: "0.1.0", T3Commit: "pinned-commit", Drivers: map[string]extproto.DriverInfo{"pi": {SDKVersion: "locked", Caps: caps}}}}},
		{extproto.Invoke, extproto.InvokeParams{Op: operation, Parent: parent, Name: "echo.run", Args: json.RawMessage(`{"text":"hi"}`), Deadline: now, Work: work}, extproto.InvokeResult{Accepted: true}},
		{extproto.Status, extproto.StatusParams{Op: operation}, extproto.StatusResult{Op: operation, State: "unknown", Error: &public}},
		{extproto.Cancel, extproto.CancelParams{Op: operation}, extproto.CancelResult{Accepted: true}},
		{extproto.Reconcile, extproto.ReconcileParams{Open: []host.WorkRecord{{ID: work, Op: operation, Name: "echo.run", Plugin: "echo", State: "unknown", Version: 1, CreatedAt: now, UpdatedAt: now, Attempts: []host.AttemptRecord{{ID: ids.NewAttempt(), Work: work, Ordinal: 1, Kind: "echo.run", Intent: json.RawMessage(`{"target":"x"}`), State: "started", StartedAt: &now}}}}}, extproto.ReconcileResult{Observations: []host.Observation{{Work: work, State: host.ObservationUnknown}, {Work: ids.NewWork(), State: host.ObservationSucceeded, Data: map[string]string{"receipt": "confirmed"}, Evidence: &host.Evidence{Kind: host.EvidenceResultRecord, Reference: "echo:receipt-1", ObservedAt: now}}}}},
		{extproto.Shutdown, extproto.ShutdownParams{Drain: true, TimeoutMS: 30000}, extproto.ShutdownResult{Accepted: true}},
		{extproto.HostResult, extproto.HostResultParams{Op: operation, OK: false, Error: &public}, extproto.HostResultResult{Accepted: true}},
		{extproto.HostProgress, extproto.HostProgressParams{Op: operation, Stage: "running", Done: &zero, Total: &total}, extproto.HostProgressResult{Accepted: true}},
		{extproto.HostCall, extproto.HostCallParams{Parent: parent, Name: "echo.run", Args: json.RawMessage(`{"text":"hi"}`)}, extproto.HostCallResult{Op: operation, Err: errs.New(errs.NotFound, "missing", "未找到")}},
		{extproto.HostEmit, extproto.HostEmitParams{ID: ids.NewEvent(), Type: event.WorkProgress, At: now, Node: "node_pc", Op: operation, Resource: string(work), Seq: 1, Data: json.RawMessage(`{"done":0}`)}, extproto.HostEmitResult{Accepted: true}},
		{extproto.HostLog, extproto.HostLogParams{Op: operation, Level: "info", Message: "完成", Fields: map[string]any{"stage": "running"}}, extproto.HostLogResult{Accepted: true}},
	}
	for _, tt := range cases {
		t.Run(tt.method, func(t *testing.T) {
			p, err := json.Marshal(tt.params)
			if err != nil {
				t.Fatal(err)
			}
			request := extproto.Request{JSONRPC: extproto.Version, ID: json.RawMessage(`1`), Method: tt.method, Params: p}
			wire, err := json.Marshal(request)
			if err != nil {
				t.Fatal(err)
			}
			var got extproto.Request
			if err = json.Unmarshal(wire, &got); err != nil {
				t.Fatal(err)
			}
			roundTrip(t, tt.params, got.Params)
			result, err := json.Marshal(tt.result)
			if err != nil {
				t.Fatal(err)
			}
			reply := extproto.Response{JSONRPC: extproto.Version, ID: got.ID, Result: result}
			wire, err = json.Marshal(reply)
			if err != nil {
				t.Fatal(err)
			}
			var decoded extproto.Response
			if err = json.Unmarshal(wire, &decoded); err != nil {
				t.Fatal(err)
			}
			roundTrip(t, tt.result, decoded.Result)
		})
	}
}
func roundTrip(t *testing.T, want any, data []byte) {
	t.Helper()
	dst := reflect.New(reflect.TypeOf(want))
	if err := json.Unmarshal(data, dst.Interface()); err != nil {
		t.Fatal(err)
	}
	a, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(dst.Elem().Interface())
	if err != nil {
		t.Fatal(err)
	}
	if string(a) != string(b) {
		t.Fatalf("JSON 往返变化：\n%s\n%s", a, b)
	}
}
func TestRPCErrorAndNotification(t *testing.T) {
	message := extproto.Response{JSONRPC: extproto.Version, ID: json.RawMessage(`"request-1"`), Error: &extproto.RPCError{Code: -32601, Message: "Method not found", Data: json.RawMessage(`{"method":"future"}`)}}
	data, err := json.Marshal(message)
	if err != nil {
		t.Fatal(err)
	}
	roundTrip(t, message, data)
	var req extproto.Request
	if err = json.Unmarshal([]byte(`{"jsonrpc":"2.0","method":"host.log","params":{"msg":"hi"},"future":true}`), &req); err != nil {
		t.Fatal(err)
	}
	if len(req.ID) != 0 || req.Method != extproto.HostLog {
		t.Fatal("通知或未知字段处理错误")
	}
}
