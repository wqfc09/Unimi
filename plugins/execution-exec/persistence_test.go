//go:build darwin || linux

package exec

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/logging"
	"github.com/wqfc09/unimi/core/contract/op"
)

func TestPersistentOutputAndReceipts(t *testing.T) {
	for _, test := range []struct {
		name, script, state, text string
		timeout                   int64
	}{
		{"success", "printf saved", host.ObservationSucceeded, "saved", 0},
		{"failure", "printf failed; exit 7", host.ObservationFailed, "failed", 0},
		{"cancelled", "printf cancelled; sleep 5", host.ObservationCancelled, "cancelled", 50},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, state := t.TempDir(), t.TempDir()
			m, err := New(root, state)
			if err != nil {
				t.Fatal(err)
			}
			h := newHandle()
			started := time.Now().UTC()
			operation := ids.NewOp()
			result, runErr := m.run(context.Background(), RunInput{Script: test.script, TimeoutMS: test.timeout}, h)
			if got := resultState(runErr); got != test.state {
				t.Fatalf("run state=%s error=%v", got, runErr)
			}
			ended := time.Now().UTC()
			attemptState := "succeeded"
			if runErr != nil {
				attemptState = "failed"
			}
			receipt, err := json.Marshal(op.Result{Op: operation, Data: result, Err: errs.Normalize(runErr)})
			if err != nil {
				t.Fatal(err)
			}
			record := host.WorkRecord{ID: h.id, Op: operation, Name: "exec.run", Plugin: "exec", State: "unknown", CreatedAt: started, Attempts: []host.AttemptRecord{{ID: ids.NewAttempt(), Work: h.id, Kind: "exec.run", State: attemptState, Result: receipt, StartedAt: &started, EndedAt: &ended}}}
			if err = m.Close(context.Background()); err != nil {
				t.Fatal(err)
			}
			outputPath := filepath.Join(state, string(h.id)+".output")
			for path, mode := range map[string]os.FileMode{state: 0700, outputPath: 0600} {
				info, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				if info.Mode().Perm() != mode {
					t.Fatalf("mode %s=%o want=%o", path, info.Mode().Perm(), mode)
				}
			}
			reopened, err := New(root, state)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close(context.Background())
			reopened.call = func(_ context.Context, request op.Request) op.Result {
				if request.Name != "work.status" {
					t.Fatalf("unexpected operation %s", request.Name)
				}
				var input struct {
					Work string `json:"work"`
				}
				if err := json.Unmarshal(request.Args, &input); err != nil {
					t.Fatal(err)
				}
				if input.Work != string(record.ID) {
					t.Fatalf("unexpected work %s", input.Work)
				}
				return op.Result{Data: record}
			}
			observations, err := reopened.Reconcile(context.Background(), []host.WorkRecord{record})
			if err != nil {
				t.Fatal(err)
			}
			got := observations[0]
			if got.Data.(RunOutput).OutputState != "available" {
				t.Fatalf("output state: %+v", got.Data)
			}
			if got.State != test.state || got.Evidence == nil || got.Evidence.Kind != host.EvidenceResultRecord || got.Evidence.Reference != "attempt:"+string(record.Attempts[0].ID) || !got.Evidence.ObservedAt.Equal(ended) {
				t.Fatalf("observation=%+v", got)
			}
			v, err := reopened.attach(context.Background(), AttachInput{Work: string(h.id)}, nil)
			if err != nil {
				t.Fatal(err)
			}
			historical := v.(AttachOutput)
			if historical.Data != test.text || !historical.Historical || historical.Done || historical.State != "unknown" || !historical.TruncationKnown {
				t.Fatalf("unknown history=%+v", historical)
			}
			record.State = test.state
			record.EndedAt = &ended
			v, err = reopened.attach(context.Background(), AttachInput{Work: string(h.id)}, nil)
			if err != nil {
				t.Fatal(err)
			}
			historical = v.(AttachOutput)
			if historical.Data != test.text || !historical.Historical || !historical.Done || historical.State != test.state {
				t.Fatalf("terminal history=%+v", historical)
			}
			if test.name != "success" {
				if err = os.Remove(outputPath); err != nil {
					t.Fatal(err)
				}
				observations, err = reopened.Reconcile(context.Background(), []host.WorkRecord{record})
				if err != nil || observations[0].State != test.state || observations[0].Err == nil || observations[0].Err.Code != errs.Normalize(runErr).Code || observations[0].Data.(RunOutput).OutputState != "missing" || observations[0].Evidence == nil {
					t.Fatalf("missing output erased execution result: %+v error=%v", observations, err)
				}
				return
			}
			completed := record
			record.Attempts = nil
			v, err = reopened.attach(context.Background(), AttachInput{Work: string(h.id)}, nil)
			if err != nil {
				t.Fatal(err)
			}
			historical = v.(AttachOutput)
			if historical.Data != "saved" || historical.Done || historical.State != "unknown" || historical.TruncationKnown {
				t.Fatalf("incomplete history=%+v", historical)
			}
			observations, err = reopened.Reconcile(context.Background(), []host.WorkRecord{record})
			if err != nil || observations[0].State != "unknown" || observations[0].Evidence != nil {
				t.Fatalf("incomplete observation=%+v error=%v", observations, err)
			}

			record = completed
			if err = os.WriteFile(outputPath, []byte("changed"), 0600); err != nil {
				t.Fatal(err)
			}
			observations, err = reopened.Reconcile(context.Background(), []host.WorkRecord{record})
			if err != nil || observations[0].State != test.state || observations[0].Data.(RunOutput).OutputState != "changed" || observations[0].Evidence == nil {
				t.Fatalf("changed observation=%+v error=%v", observations, err)
			}
			if err = os.Remove(outputPath); err != nil {
				t.Fatal(err)
			}
			observations, err = reopened.Reconcile(context.Background(), []host.WorkRecord{record})
			if err != nil || observations[0].State != test.state || observations[0].Data.(RunOutput).OutputState != "missing" || observations[0].Evidence == nil {
				t.Fatalf("missing observation=%+v error=%v", observations, err)
			}

			_, err = reopened.attach(context.Background(), AttachInput{Work: string(h.id)}, nil)
			code(t, err, errs.NotFound)

			uncertain := record.Attempts[0]
			uncertain.State = "failed"
			uncertain.Result, _ = json.Marshal(op.Result{Op: operation, Data: result, Err: errs.New(errs.UnknownOutcome, "still_unknown", "结果尚未确认")})
			record.Attempts = []host.AttemptRecord{uncertain}
			observations, err = reopened.Reconcile(context.Background(), []host.WorkRecord{record})
			if err != nil || observations[0].State != host.ObservationUnknown || observations[0].Evidence != nil {
				t.Fatalf("unknown receipt observation=%+v error=%v", observations, err)
			}
			record = completed
			record.Plugin = "files"
			_, err = reopened.attach(context.Background(), AttachInput{Work: string(h.id)}, nil)
			code(t, err, errs.Precondition)
			reopened.call = func(context.Context, op.Request) op.Result {
				return op.Result{Err: errs.New(errs.PermissionDenied, "denied", "拒绝")}
			}
			_, err = reopened.attach(context.Background(), AttachInput{Work: string(h.id)}, nil)
			code(t, err, errs.PermissionDenied)
			_, err = reopened.attach(context.Background(), AttachInput{Work: "../outside"}, nil)
			code(t, err, errs.InvalidInput)
		})
	}
}

func TestSyncFailurePreservesExecutionReceipt(t *testing.T) {
	for _, test := range []struct {
		name, state string
		exit        int
		failure     *errs.Error
	}{
		{"success", host.ObservationSucceeded, 0, nil},
		{"failure", host.ObservationFailed, 7, effectError(errs.Precondition, "process_exit_nonzero", "命令以非零退出码结束")},
		{"cancelled", host.ObservationCancelled, -1, effectError(errs.Cancelled, "exec_timeout", "执行超时，进程组已停止")},
	} {
		t.Run(test.name, func(t *testing.T) {
			m := module(t)
			work, operation := ids.NewWork(), ids.NewOp()
			path, err := m.outputPath(string(work))
			if err != nil {
				t.Fatal(err)
			}
			file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = file.WriteString("saved"); err != nil {
				t.Fatal(err)
			}
			if err = file.Close(); err != nil {
				t.Fatal(err)
			}
			var log bytes.Buffer
			ctx := logging.WithLogger(context.Background(), slog.New(slog.NewJSONHandler(&log, nil)))
			output := syncOutput(ctx, RunOutput{Work: string(work), ExitCode: test.exit, Cursor: 5, OutputState: "available"}, file.Sync)
			if output.OutputState != "unavailable" {
				t.Fatalf("sync failure output=%+v", output)
			}
			if !strings.Contains(log.String(), "exec.output_sync_failed") || !strings.Contains(log.String(), string(work)) {
				t.Fatalf("missing sync diagnostic: %s", log.String())
			}
			receipt, err := json.Marshal(op.Result{Op: operation, Data: output, Err: test.failure})
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC()
			attemptState := "succeeded"
			if test.failure != nil {
				attemptState = "failed"
			}
			record := host.WorkRecord{ID: work, Op: operation, Name: "exec.run", Plugin: "exec", CreatedAt: now, Attempts: []host.AttemptRecord{{ID: ids.NewAttempt(), Work: work, Kind: "exec.run", State: attemptState, Result: receipt, EndedAt: &now}}}
			observations, err := m.Reconcile(context.Background(), []host.WorkRecord{record})
			if err != nil {
				t.Fatal(err)
			}
			got := observations[0]
			if got.State != test.state || got.Data.(RunOutput).OutputState != "unavailable" {
				t.Fatalf("sync failure changed execution fact: %+v", got)
			}
			if test.failure == nil {
				if got.Err != nil {
					t.Fatalf("success gained error: %v", got.Err)
				}
			} else if got.Err == nil || got.Err.Code != test.failure.Code || got.Err.Reason != test.failure.Reason {
				t.Fatalf("original execution error lost: %+v", got.Err)
			}
		})
	}
}
