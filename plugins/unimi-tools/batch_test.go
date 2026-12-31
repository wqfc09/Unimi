package unimitools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
)

type work struct {
	host.WorkHandle
	stop     chan struct{}
	receipts []error
}

func (w *work) ID() ids.WorkID                             { return "test" }
func (w *work) Cancelled() <-chan struct{}                 { return w.stop }
func (w *work) Stage(string, *host.Progress)               {}
func (w *work) Intent(string, any) (host.AttemptID, error) { return "attempt", nil }
func (w *work) Outcome(_ host.AttemptID, _ any, err error) error {
	w.receipts = append(w.receipts, err)
	return nil
}

func TestBatchBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name   string
		second Step
		calls  int
		code   errs.Code
	}{
		{"cross", Step{Tool: "env_ssh", Args: map[string]any{"ID": "other"}}, 0, errs.InvalidInput},
		{"recursive", Step{Tool: "env_batchrun"}, 0, errs.PermissionDenied},
		{"nonzero", Step{Tool: "env_ssh"}, 2, errs.Precondition},
		{"unknown", Step{Tool: "env_ssh"}, 2, errs.UnknownOutcome},
		{"cancel", Step{Tool: "env_ssh"}, 1, errs.Cancelled},
		{"revoked", Step{Tool: "env_ssh"}, 1, errs.PermissionDenied},
		{"limit", Step{Tool: "env_ssh"}, 2, errs.Precondition},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &work{stop: make(chan struct{})}
			calls := 0
			m := Module{
				OutputSize: func(context.Context, ids.WorkID) (int, error) { return 0, nil },
				Resolve:    func(ctx context.Context, _, _ string) (context.Context, error) { return ctx, nil },
				Lookup: func(_ context.Context, _, tool string) (string, bool) {
					return "env.ssh", tool == "env_ssh" && (tc.name != "revoked" || calls == 0)
				},
				call: func(_ context.Context, req op.Request) op.Result {
					calls++
					var args map[string]any
					if req.Name != "env.ssh" || json.Unmarshal(req.Args, &args) != nil || args["id"] != "mine" {
						t.Fatalf("request: %+v", req)
					}
					if tc.name == "cancel" {
						close(w.stop)
					}
					if calls == 1 {
						return op.Result{Data: map[string]int{"exit_code": 0}}
					}
					if tc.name == "unknown" {
						return op.Result{Err: errs.New(errs.UnknownOutcome, "unknown", "待核对")}
					}
					if tc.name == "limit" {
						return op.Result{Data: map[string]any{"exit_code": 0, "stdout": strings.Repeat("a", 1<<20)}}
					}
					return op.Result{Data: map[string]int{"exit_code": 7}}
				},
			}
			in := BatchInput{ID: "mine", Steps: []Step{{Tool: "env_ssh"}, tc.second, {Tool: "env_ssh"}}}
			v, err := m.run(context.Background(), in, w)
			out := v.(BatchOutput)
			if calls != tc.calls || err == nil || errs.Normalize(err).Code != tc.code || out.FailedIndex == nil || *out.FailedIndex != 1 {
				t.Fatalf("calls=%d output=%+v error=%v", calls, out, err)
			}
			if len(w.receipts) != calls || calls > 0 && w.receipts[0] != nil {
				t.Fatalf("receipts=%v", w.receipts)
			}
			raw, err := json.Marshal(out)
			if err != nil || len(raw) > 1<<20 {
				t.Fatalf("result bytes=%d err=%v", len(raw), err)
			}
		})
	}
}
