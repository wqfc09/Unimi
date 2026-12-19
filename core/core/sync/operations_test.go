package sync

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/wqfc09/unimi/core/contract/envelope"
	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/store"
)

func TestDefinitionsExposeLocalFactsOperations(t *testing.T) {
	if _, err := New(nil, "node_local"); err == nil {
		t.Fatal("nil database must be rejected")
	}

	defs := (&Replica{}).Definitions()
	if len(defs) != 3 {
		t.Fatalf("定义数量=%d", len(defs))
	}
	byName := map[string]op.Def{}
	for _, def := range defs {
		byName[def.Name] = def
		if def.Risk != op.RiskRead || def.Mode != op.ModeSync || def.Idempotency != op.IdemNatural || def.Visibility != op.VisInternal {
			t.Fatalf("同步操作策略错误: %+v", def)
		}
	}
	if byName[envelope.SyncSummary].Handler == nil {
		t.Fatalf("summary 定义错误: %+v", byName[envelope.SyncSummary])
	}
	if _, ok := byName[envelope.SyncSummary].Input.(SummaryInput); !ok {
		t.Fatalf("summary 输入类型错误: %T", byName[envelope.SyncSummary].Input)
	}
	if _, ok := byName[envelope.SyncPull].Input.(PullInput); !ok {
		t.Fatalf("pull 输入类型错误: %T", byName[envelope.SyncPull].Input)
	}
	if _, ok := byName[envelope.SyncPull].Output.([]event.Event); !ok {
		t.Fatalf("pull 输出类型错误: %T", byName[envelope.SyncPull].Output)
	}
	if byName[envelope.SyncResync].Handler == nil {
		t.Fatalf("resync 定义错误: %+v", byName[envelope.SyncResync])
	}
}

func testReplica(t *testing.T) *Replica {
	t.Helper()
	ctx := context.Background()
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"), "node_local")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.Emit(ctx, event.Event{Type: event.WorkProgress, Resource: "work_fixture", Data: json.RawMessage(`{"stage":"running"}`)}); err != nil {
		t.Fatal(err)
	}
	r, err := New(s.DB(), "node_local")
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestPullDefinitionUsesBoundedWireInput(t *testing.T) {
	r := testReplica(t)
	var pull op.Def
	for _, def := range r.Definitions() {
		if def.Name == envelope.SyncPull {
			pull = def
		}
	}
	data, err := pull.Handler(context.Background(), PullInput{ResourceIDs: []string{"work_fixture"}, Since: map[string]string{"work_fixture": "0"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := data.([]event.Event); !ok {
		t.Fatalf("pull 结果类型=%T", data)
	}
	if _, err := json.Marshal(data); err != nil {
		t.Fatal(err)
	}
}
