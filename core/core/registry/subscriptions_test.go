package registry

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/manifest"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/dispatch"
	"github.com/wqfc09/unimi/core/core/obs"
	"github.com/wqfc09/unimi/core/core/store"
	"github.com/wqfc09/unimi/core/core/work"
)

type subscriptionFixture struct {
	calls atomic.Int32
}

func (f *subscriptionFixture) Manifest() manifest.Manifest {
	return manifest.Manifest{
		ID:         "subscriber",
		Version:    "0.1.0",
		Contract:   manifest.ContractMajor,
		Kind:       manifest.Builtin,
		Operations: []string{"subscriber.handle"},
		Subscribes: map[string]string{event.WorkProgress: "subscriber.handle"},
	}
}

func (f *subscriptionFixture) Provision(_ context.Context, h host.Host) error {
	return h.RegisterOp(op.Def{
		Name:        "subscriber.handle",
		Summary:     "测试订阅处理器",
		Risk:        op.RiskWrite,
		Mode:        op.ModeSync,
		Idempotency: op.IdemKeyed,
		Visibility:  op.VisInternal,
		Input:       event.Event{},
		Handler: func(_ context.Context, args any, _ host.WorkHandle) (any, error) {
			if _, ok := args.(event.Event); !ok {
				return nil, errs.New(errs.InvalidInput, "event_shape", "订阅事件形状错误")
			}
			f.calls.Add(1)
			return nil, nil
		},
	})
}

func (*subscriptionFixture) Capabilities() []host.Capability {
	return []host.Capability{{Name: "subscription", Ready: true}}
}
func (*subscriptionFixture) Close(context.Context) error { return nil }

func TestDeliverEventsUsesPluginCursorAndIdempotency(t *testing.T) {
	ctx := authz.WithPrincipal(context.Background(), authz.Principal{ID: "prn_test", Access: authz.Access{Owner: true}})
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"), "node_test")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	d := dispatch.New(s.DB(), obs.New(s.DB(), slog.New(slog.NewJSONHandler(io.Discard, nil))), "node_test", authz.LocalPolicy{})
	manager := work.New(s)
	d.BindWork(manager)
	r := New(s, d, Options{})
	fixture := &subscriptionFixture{}
	if err := r.Load(ctx, fixture); err != nil {
		t.Fatal(err)
	}
	if err := s.Emit(ctx, event.Event{Type: event.WorkProgress, Resource: string(ids.NewWork()), Op: ids.NewOp(), Data: json.RawMessage(`{"stage":"running"}`)}); err != nil {
		t.Fatal(err)
	}
	if got, err := r.DeliverEvents(ctx, 10); err != nil || got != 1 {
		t.Fatalf("第一次投递失败：count=%d err=%v", got, err)
	}
	if fixture.calls.Load() != 1 {
		t.Fatalf("订阅处理次数=%d", fixture.calls.Load())
	}
	if got, err := r.DeliverEvents(ctx, 10); err != nil || got != 0 {
		t.Fatalf("重复投递失败：count=%d err=%v", got, err)
	}
	if fixture.calls.Load() != 1 {
		t.Fatalf("幂等键未挡住重复处理：%d", fixture.calls.Load())
	}
	var source, resource string
	var cursor int64
	if err := s.DB().QueryRowContext(ctx, `SELECT source_node,resource_id,applied_seq FROM consumer_cursor WHERE consumer='plugin:subscriber'`).Scan(&source, &resource, &cursor); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			t.Fatal("插件游标为空")
		}
		t.Fatal(err)
	}
	if source != "node_test" || resource == "" || cursor != 1 {
		t.Fatalf("插件游标错误: source=%s resource=%s seq=%d", source, resource, cursor)
	}
}
