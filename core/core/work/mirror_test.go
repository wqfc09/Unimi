package work

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
)

func TestMirrorSameVersionAndCleanup(t *testing.T) {
	ctx := context.Background()
	m, _ := setup(t)
	plan := json.RawMessage(`{"id":"private-binding","command":"private-command"}`)
	digest := fmt.Sprintf("%x", sha256.Sum256(plan))
	spec := Spec{Op: ids.NewOp(), Name: "env.run", Plugin: "unimi-tools", Principal: "private-owner", ProviderRef: "unimi-tools:private-ref:" + digest, ConfigVersion: 1, Plan: plan}
	ready := make(chan host.WorkHandle, 1)
	release := make(chan struct{})
	id := workID(t, m.Start(ctx, spec, func(ctx context.Context, _ any, h host.WorkHandle) (any, error) {
		h.Stage("env.ssh", &host.Progress{Total: 1})
		ready <- h
		<-release
		return nil, nil
	}, nil))
	h := <-ready
	finish := sync.OnceFunc(func() {
		close(release)
		if _, err := m.Wait(ctx, id); err != nil {
			t.Error(err)
		}
	})
	defer finish()
	read := func() MirrorSnapshot {
		t.Helper()
		v, err := m.Mirror(ctx, id, spec.Principal, "private-ref", 1)
		if err != nil || v.PlanDigest != digest || v.Steps != 1 {
			t.Fatalf("镜像 %+v %v", v, err)
		}
		return v
	}
	before := read()
	attempt, err := h.Intent("env.ssh", map[string]int{"index": 0})
	if err != nil {
		t.Fatal(err)
	}
	pending := read()
	if before.Uncertain || !pending.Uncertain || pending.Version != before.Version || pending.LastAttempt != attempt {
		t.Fatal(pending)
	}
	if err := h.Outcome(attempt, op.Result{Op: ids.NewOp(), Data: "private-output"}, nil); err != nil {
		t.Fatal(err)
	}
	done := read()
	if done.Version != pending.Version || done.Uncertain || len(done.Completed) != 1 || done.Completed[0].Ordinal != 1 {
		t.Fatal(done)
	}
	raw, err := json.Marshal(done)
	if err != nil || strings.Contains(string(raw), "private-") || strings.Contains(string(raw), string(attempt)) || strings.Contains(string(raw), "env.ssh") {
		t.Fatalf("投影泄露 %s %v", raw, err)
	}
	finish()
	final := read()
	if final.State != "succeeded" || len(final.Completed) != 1 || final.Completed[0] != done.Completed[0] {
		t.Fatal(final)
	}
	for _, bad := range []struct {
		owner, ref string
		version    int64
	}{{"other", "private-ref", 1}, {spec.Principal, "private", 1}, {spec.Principal, "private-ref", 2}} {
		_, err := m.Mirror(ctx, id, bad.owner, bad.ref, bad.version)
		assertCode(t, err, errs.PermissionDenied)
	}
}
