//go:build darwin || linux

package exec

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
)

type handle struct {
	id             ids.WorkID
	cancel         chan struct{}
	intent, result []byte
	intentErr      error
}

func (h *handle) ID() ids.WorkID             { return h.id }
func (*handle) Stage(string, *host.Progress) {}
func (h *handle) Intent(_ string, v any) (host.AttemptID, error) {
	h.intent, _ = json.Marshal(v)
	return "attempt", h.intentErr
}
func (h *handle) Outcome(_ host.AttemptID, v any, _ error) error {
	h.result, _ = json.Marshal(v)
	return nil
}
func (h *handle) Cancelled() <-chan struct{} { return h.cancel }
func newHandle() *handle                     { return &handle{id: ids.NewWork(), cancel: make(chan struct{})} }
func module(t *testing.T) *Module {
	t.Helper()
	m, err := New(t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := m.Close(ctx); err != nil {
			t.Error(err)
		}
	})
	return m
}
func code(t *testing.T, err error, want errs.Code) {
	t.Helper()
	var e *errs.Error
	if !errors.As(err, &e) {
		t.Fatalf("non-contract error=%v want %s", err, want)
	}
	if e.Code != want {
		t.Fatalf("error=%v cause=%v want %s", err, e.Cause, want)
	}
}
func output(t *testing.T, m *Module, h *handle) AttachOutput {
	t.Helper()
	v, err := m.attach(context.Background(), AttachInput{Work: string(h.id)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return v.(AttachOutput)
}

func TestRunOutputAndBoundary(t *testing.T) {
	m := module(t)
	t.Setenv("UNIMI_HOST_FAKE_SECRET", "host-secret")
	h := newHandle()
	v, err := m.run(context.Background(), RunInput{Script: "printf '%s' \"$EXPLICIT_SECRET\"; printf 'err' >&2; test -z \"$UNIMI_HOST_FAKE_SECRET\"; exit 7", Env: map[string]string{"EXPLICIT_SECRET": "fake-secret"}}, h)
	code(t, err, errs.Precondition)
	if got := v.(RunOutput); got.ExitCode != 7 || got.Truncated {
		t.Fatalf("%+v", got)
	}
	got := output(t, m, h)
	if got.Data != "fake-secreterr" || !got.Done {
		t.Fatalf("%+v", got)
	}
	if strings.Contains(string(h.intent)+string(h.result), "fake-secret") {
		t.Fatal("secret persisted in Work records")
	}
	for _, cwd := range []string{"..", m.root} {
		_, err = m.run(context.Background(), RunInput{Cwd: cwd, Argv: []string{"pwd"}}, newHandle())
		if err == nil {
			t.Fatalf("accepted cwd %s", cwd)
		}
	}
	if err = os.Symlink(t.TempDir(), filepath.Join(m.root, "outside")); err != nil {
		t.Fatal(err)
	}
	_, err = m.run(context.Background(), RunInput{Cwd: "outside", Argv: []string{"pwd"}}, newHandle())
	code(t, err, errs.PermissionDenied)
	blocked := newHandle()
	blocked.intentErr = errors.New("store failed")
	_, err = m.run(context.Background(), RunInput{Script: "touch forbidden"}, blocked)
	if err == nil {
		t.Fatal("expected intent failure")
	}
	if _, err = os.Stat(filepath.Join(m.root, "forbidden")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("command ran after failed intent")
	}
	h = newHandle()
	_, err = m.run(context.Background(), RunInput{Script: "head -c 8388624 /dev/zero"}, h)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := m.lookup(string(h.id))
	if s.size != maxOutput || !s.truncated {
		t.Fatalf("output cap size=%d truncated=%v", s.size, s.truncated)
	}
	if got := output(t, m, h); len(got.Data) != pageSize || !got.Truncated {
		t.Fatalf("pagination len=%d truncated=%v", len(got.Data), got.Truncated)
	}
	h = newHandle()
	_, err = m.run(context.Background(), RunInput{Script: "printf '%65535s' ''; printf '界!'"}, h)
	if err != nil {
		t.Fatal(err)
	}
	first := output(t, m, h)
	if first.Cursor != 65535 {
		t.Fatalf("split UTF-8 cursor: %d", first.Cursor)
	}
	next, err := m.attach(context.Background(), AttachInput{Work: string(h.id), Cursor: first.Cursor}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if next.(AttachOutput).Data != "界!" {
		t.Fatalf("unicode output: %+v", next)
	}
	observations, reconcileErr := m.Reconcile(context.Background(), []host.WorkRecord{{ID: h.id}})
	if reconcileErr != nil || len(observations) != 1 || observations[0].State != host.ObservationUnknown || observations[0].Err.Code != errs.UnknownOutcome {
		t.Fatalf("reconcile: %+v %v", observations, reconcileErr)
	}
}

func TestPipeInputAndPTYUnavailable(t *testing.T) {
	m := module(t)
	_, err := m.run(context.Background(), RunInput{Argv: []string{"/bin/sh"}, PTY: true}, newHandle())
	code(t, err, errs.Unavailable)
	h := newHandle()
	done := make(chan error, 1)
	go func() {
		_, err := m.run(context.Background(), RunInput{Script: "read value; printf 'received:%s' \"$value\"", TimeoutMS: 3000}, h)
		done <- err
	}()
	deadline := time.Now().Add(time.Second)
	for {
		s, err := m.lookup(string(h.id))
		if err == nil {
			s.mu.Lock()
			ready := s.input != nil
			s.mu.Unlock()
			if ready {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("stdin not ready")
		}
		time.Sleep(time.Millisecond)
	}
	if _, err := m.input(context.Background(), InputInput{Work: string(h.id), Data: "hello\n", EOF: true}, nil); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := output(t, m, h); got.Data != "received:hello" {
		t.Fatalf("%+v", got)
	}
}

func TestCancelTimeoutAndBackground(t *testing.T) {
	for _, mode := range []string{"cancel", "timeout", "parent_exit"} {
		t.Run(mode, func(t *testing.T) {
			m := module(t)
			h := newHandle()
			done := make(chan error, 1)
			script := "sleep 20 & child=$!; printf '%s %s' \"$$\" \"$child\"; wait"
			input := RunInput{Script: script}
			if mode == "timeout" {
				input.TimeoutMS = 150
			}
			if mode == "parent_exit" {
				input.Script = "sleep 20 & child=$!; printf '%s %s' \"$$\" \"$child\""
			}
			go func() { _, err := m.run(context.Background(), input, h); done <- err }()
			var pids []int
			deadline := time.Now().Add(time.Second)
			for {
				if s, err := m.lookup(string(h.id)); err == nil {
					s.mu.Lock()
					ready := s.size > 0
					s.mu.Unlock()
					if ready {
						for _, word := range strings.Fields(output(t, m, h).Data) {
							pid, err := strconv.Atoi(word)
							if err != nil {
								t.Fatal(err)
							}
							pids = append(pids, pid)
						}
						if len(pids) == 2 {
							break
						}
					}
				}
				if time.Now().After(deadline) {
					t.Fatal("child pid missing")
				}
				time.Sleep(time.Millisecond)
			}
			if mode == "cancel" {
				close(h.cancel)
			}
			err := <-done
			if mode == "cancel" {
				code(t, err, errs.Cancelled)
			} else if mode == "timeout" {
				code(t, err, errs.Cancelled)
				failure := err.(*errs.Error)
				if failure.Reason != "exec_timeout" || failure.SideEffect != errs.SideEffectPossible || failure.Retryable {
					t.Fatalf("invalid running timeout result: %+v", failure)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			for _, pid := range pids {
				if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
					t.Fatalf("pid %d remains: %v", pid, err)
				}
			}
		})
	}
}
