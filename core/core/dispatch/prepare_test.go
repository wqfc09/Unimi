package dispatch_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/dispatch"
)

type preparedRequestGate struct{ request op.Request }

func (*preparedRequestGate) Name() string { return "prepared-request" }
func (g *preparedRequestGate) Check(_ context.Context, _ op.Def, req op.Request) error {
	g.request = req
	return nil
}

func TestPrepareRunsAfterDecodeBeforeHandlerAndRecordsRejection(t *testing.T) {
	d, state, _, ctx := setup(t)
	type input struct {
		Path string `json:"path" min:"1"`
	}
	called, executed := 0, 0
	gate := &preparedRequestGate{}
	if err := d.AddGate(gate); err != nil {
		t.Fatal(err)
	}
	d.BindPrepare(func(_ context.Context, _ op.Def, args any) (dispatch.Prepared, error) {
		called++
		in := args.(input)
		if in.Path == "denied" {
			return dispatch.Prepared{}, errs.New(errs.PermissionDenied, "scope_denied", "实际路径没有可授权范围")
		}
		in.Path = "resolved"
		return dispatch.Prepared{Args: in, Workspace: "ws_real", Resources: []string{"ws_real"}}, nil
	})
	def := definition("prepare.test", op.RiskRead, func(_ context.Context, args any, _ host.WorkHandle) (any, error) {
		executed++
		return args.(input).Path, nil
	})
	def.Input = input{}
	if err := d.Register("test", def); err != nil {
		t.Fatal(err)
	}
	invalid := d.Call(ctx, op.Request{Name: def.Name, Args: json.RawMessage(`{"path":0}`)})
	if invalid.Err == nil || called != 0 {
		t.Fatal("invalid decoded input reached preparer")
	}
	deadline := time.Now().Add(time.Minute)
	result := d.Call(ctx, op.Request{Name: def.Name, Args: json.RawMessage(`{"path":"valid"}`), Deadline: deadline, IdempotencyKey: "prepare-key"})
	if result.Err != nil || result.Data != "resolved" || called != 1 || executed != 1 {
		t.Fatalf("prepared input was not executed: %+v", result)
	}
	var gateInput input
	if err := json.Unmarshal(gate.request.Args, &gateInput); err != nil {
		t.Fatal(err)
	}
	if gateInput.Path != result.Data || gateInput.Path != "resolved" || gate.request.Name != def.Name || gate.request.Deadline != deadline || gate.request.IdempotencyKey != "prepare-key" {
		t.Fatalf("gate did not receive prepared arguments and request metadata: %+v result=%+v", gate.request, result)
	}
	denied := d.Call(ctx, op.Request{Name: def.Name, Args: json.RawMessage(`{"path":"denied"}`)})
	if denied.Err == nil || denied.Err.Reason != "scope_denied" || executed != 1 {
		t.Fatalf("scope denial reached handler: %+v", denied)
	}
	var ended, audits int
	if err := state.DB().QueryRow(`SELECT count(*) FROM op_log WHERE id=? AND ended_at IS NOT NULL`, denied.Op).Scan(&ended); err != nil {
		t.Fatal(err)
	}
	if err := state.DB().QueryRow(`SELECT count(*) FROM audit WHERE op=? AND decision='denied'`, denied.Op).Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if ended != 1 || audits != 1 {
		t.Fatalf("scope denial lost trace/audit: ended=%d audits=%d", ended, audits)
	}
}
