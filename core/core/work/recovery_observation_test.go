package work

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/core/store"
)

func insertRecoverable(t *testing.T, s *store.Store, plugin, provider string) host.WorkRecord {
	t.Helper()
	ctx := context.Background()
	id, operation := ids.NewWork(), ids.NewOp()
	now := time.Now().UTC().UnixMilli()
	if _, err := s.DB().ExecContext(ctx, `INSERT INTO work(id,op,name,plugin,provider_ref,config_version,state,created_at,updated_at) VALUES(?,?,?,?,?,1,'running',?,?)`, id, operation, "echo.run", plugin, provider, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().ExecContext(ctx, `INSERT INTO op_log(id,name,node,entry,work,started_at) VALUES(?,'echo.run','node_test','internal',?,?)`, operation, id, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().ExecContext(ctx, `INSERT INTO work_attempt(id,work,ordinal,kind,intent,state,started_at) VALUES(?,?,1,'echo.write','{"target":"receipt"}','started',?)`, ids.NewAttempt(), id, now); err != nil {
		t.Fatal(err)
	}
	record, err := New(s).Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return record
}

func evidence() *host.Evidence {
	return &host.Evidence{Kind: host.EvidenceResultRecord, Reference: "echo:receipt-1", ObservedAt: time.Now().UTC()}
}

func TestRecoveryAppliesExplicitPartialObservationsAtomically(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := store.Open(ctx, path, "node_test")
	if err != nil {
		t.Fatal(err)
	}
	success := insertRecoverable(t, s, "echo", "provider_a")
	failed := insertRecoverable(t, s, "echo", "provider_b")
	unknownWork := insertRecoverable(t, s, "echo", "provider_c")
	omitted := insertRecoverable(t, s, "echo", "provider_d")
	stopped := insertRecoverable(t, s, "echo", "provider_e")
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = store.Open(ctx, path, "node_test")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	m := New(s)
	partial := errors.New("one provider remains unavailable")
	reconciler := reconcileFunc(func(_ context.Context, open []host.WorkRecord) ([]host.Observation, error) {
		if len(open) != 5 {
			t.Fatal("恢复列表不完整")
		}
		for _, record := range open {
			if record.State != string(Unknown) {
				t.Fatal("观察前仍声称运行中")
			}
		}
		return []host.Observation{
			{Work: success.ID, State: host.ObservationSucceeded, Data: map[string]string{"receipt": "confirmed"}, Evidence: evidence()},
			{Work: failed.ID, State: host.ObservationFailed, Err: errs.Wrap(errors.New("private-cause"), errs.Precondition, "external_failure", "外部任务已失败"), Evidence: evidence()},
			{Work: unknownWork.ID, State: host.ObservationUnknown, Data: map[string]string{"checked": "partial fact"}, Evidence: evidence()},
			{Work: stopped.ID, State: host.ObservationCancelled, Evidence: &host.Evidence{Kind: host.EvidenceProcessExit, Reference: "pid:confirmed-exit", ObservedAt: time.Now().UTC()}},
		}, partial
	})
	if err = m.Recover(ctx, map[string]host.Reconciler{"echo": reconciler}); !errors.Is(err, partial) {
		t.Fatalf("部分错误被隐藏：%v", err)
	}
	cases := []struct {
		original host.WorkRecord
		state    State
		code     string
	}{{success, Succeeded, ""}, {failed, Failed, string(errs.Precondition)}, {unknownWork, Unknown, string(errs.UnknownOutcome)}, {omitted, Unknown, string(errs.UnknownOutcome)}, {stopped, Cancelled, string(errs.Cancelled)}}
	for _, tt := range cases {
		record, err := m.Get(ctx, tt.original.ID)
		if err != nil {
			t.Fatal(err)
		}
		if record.State != string(tt.state) || record.Op != tt.original.Op || record.ProviderRef != tt.original.ProviderRef {
			t.Fatalf("状态或身份改变：%+v", record)
		}
		if (record.EndedAt != nil) != terminal(tt.state) {
			t.Fatal("未证实任务被标终结")
		}
		if record.Attempts[0].State != "unknown" {
			t.Fatal("没有逐次尝试证据，却改写了历史尝试")
		}
		var saved recoveryResult
		if err = json.Unmarshal(record.Result, &saved); err != nil {
			t.Fatal(err)
		}
		if len(saved.UnresolvedAttempts) != 1 || saved.UnresolvedAttempts[0] != record.Attempts[0].ID {
			t.Fatal("结果没有显式列出未决尝试")
		}
		if terminal(tt.state) && saved.Evidence == nil {
			t.Fatal("终态证据未保存")
		}
		if tt.state == Cancelled && (saved.Err == nil || saved.Err.SideEffect != errs.SideEffectPossible) {
			t.Fatal("只证明退出，却宣称未发生副作用")
		}

		if strings.Contains(string(record.Result), "private-cause") {
			t.Fatal("内部错误原因进入持久公开结果")
		}
		var code string
		var ended int64
		if err = s.DB().QueryRowContext(ctx, `SELECT coalesce(code,''),ended_at FROM op_log WHERE id=?`, record.Op).Scan(&code, &ended); err != nil || code != tt.code || ended == 0 {
			t.Fatalf("op_log未同步：%s %v", code, err)
		}
		var lastState string
		if err = s.DB().QueryRowContext(ctx, `SELECT json_extract(data,'$.state') FROM outbox WHERE resource=? ORDER BY seq DESC LIMIT 1`, record.ID).Scan(&lastState); err != nil || lastState != record.State {
			t.Fatal("outbox未同步最终观察")
		}
	}
	var count int
	if err = s.DB().QueryRowContext(ctx, `SELECT count(*) FROM work`).Scan(&count); err != nil || count != 5 {
		t.Fatal("恢复创建了额外任务")
	}
	if len(m.workers) != 0 {
		t.Fatal("恢复重新启动了worker")
	}

	unknownOnly := reconcileFunc(func(context.Context, []host.WorkRecord) ([]host.Observation, error) {
		return []host.Observation{{Work: unknownWork.ID, State: host.ObservationUnknown}}, nil
	})
	if err = m.Recover(ctx, map[string]host.Reconciler{"echo": unknownOnly}); err != nil {
		t.Fatal(err)
	}
	preserved, err := m.Get(ctx, unknownWork.ID)
	if err != nil {
		t.Fatal(err)
	}
	var previous recoveryResult
	if err = json.Unmarshal(preserved.Result, &previous); err != nil {
		t.Fatal(err)
	}
	if previous.Evidence == nil || previous.Data.(map[string]any)["checked"] != "partial fact" {
		t.Fatal("再次恢复丢失已核实的部分事实")
	}
	replacementEvidence := &host.Evidence{Kind: host.EvidenceResultRecord, Reference: "echo:new-snapshot", ObservedAt: time.Now().UTC()}
	replacement := reconcileFunc(func(context.Context, []host.WorkRecord) ([]host.Observation, error) {
		return []host.Observation{{Work: unknownWork.ID, State: host.ObservationUnknown, Data: map[string]string{"fresh": "only"}, Evidence: replacementEvidence}}, nil
	})
	if err = m.Recover(ctx, map[string]host.Reconciler{"echo": replacement}); err != nil {
		t.Fatal(err)
	}
	replaced, err := m.Get(ctx, unknownWork.ID)
	if err != nil {
		t.Fatal(err)
	}
	var snapshot recoveryResult
	if err = json.Unmarshal(replaced.Result, &snapshot); err != nil {
		t.Fatal(err)
	}
	values := snapshot.Data.(map[string]any)
	if len(values) != 1 || values["fresh"] != "only" || snapshot.Evidence.Reference != "echo:new-snapshot" {
		t.Fatal("非空观察没有按完整新快照替换")
	}

}

func TestRecoveryRejectsInvalidObservationBatch(t *testing.T) {
	for _, scenario := range []string{"missing_evidence", "duplicate", "cross_plugin", "unknown_id", "running", "stale_version"} {
		t.Run(scenario, func(t *testing.T) {
			m, s := setup(t)
			ctx := context.Background()
			own := insertRecoverable(t, s, "echo", "provider_a")
			foreign := insertRecoverable(t, s, "other", "provider_b")
			reconciler := reconcileFunc(func(_ context.Context, open []host.WorkRecord) ([]host.Observation, error) {
				good := host.Observation{Work: own.ID, State: host.ObservationSucceeded, Evidence: evidence()}
				observations := []host.Observation{good}
				switch scenario {
				case "missing_evidence":
					observations[0].Evidence = nil
				case "duplicate":
					observations = append(observations, good)
				case "cross_plugin":
					other := good
					other.Work = foreign.ID
					observations = append(observations, other)
				case "unknown_id":
					other := good
					other.Work = ids.NewWork()
					observations = append(observations, other)
				case "running":
					observations[0].State = "running"
				case "stale_version":
					if _, err := s.DB().ExecContext(ctx, `UPDATE work SET version=version+1 WHERE id=?`, own.ID); err != nil {
						t.Fatal(err)
					}
				}
				return observations, nil
			})
			if err := m.Recover(ctx, map[string]host.Reconciler{"echo": reconciler}); err == nil {
				t.Fatal("非法批次被接受")
			}
			for _, id := range []ids.WorkID{own.ID, foreign.ID} {
				record, err := m.Get(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				if record.State != string(Unknown) || record.EndedAt != nil {
					t.Fatal("非法批次部分落库，或越权更新")
				}
			}
			var finals int
			if err := s.DB().QueryRowContext(ctx, `SELECT count(*) FROM outbox WHERE json_extract(data,'$.state') IN ('succeeded','failed','cancelled')`).Scan(&finals); err != nil || finals != 0 {
				t.Fatal("拒绝批次仍发终态事件")
			}
		})
	}
}

func TestRecoveryRollsBackWorkAndTraceWhenOutboxFails(t *testing.T) {
	m, s := setup(t)
	ctx := context.Background()
	record := insertRecoverable(t, s, "echo", "provider_a")
	if _, err := s.DB().ExecContext(ctx, `CREATE TRIGGER reject_terminal_event BEFORE INSERT ON outbox WHEN json_extract(NEW.data,'$.state')='succeeded' BEGIN SELECT RAISE(ABORT,'event rejected'); END`); err != nil {
		t.Fatal(err)
	}
	reconciler := reconcileFunc(func(context.Context, []host.WorkRecord) ([]host.Observation, error) {
		return []host.Observation{{Work: record.ID, State: host.ObservationSucceeded, Evidence: evidence()}}, nil
	})
	if err := m.Recover(ctx, map[string]host.Reconciler{"echo": reconciler}); err == nil {
		t.Fatal("outbox失败未返回")
	}
	got, err := m.Get(ctx, record.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != string(Unknown) || got.EndedAt != nil {
		t.Fatal("outbox失败仍提交Work终态")
	}
	var code string
	if err = s.DB().QueryRowContext(ctx, `SELECT code FROM op_log WHERE id=?`, record.Op).Scan(&code); err != nil || code != string(errs.UnknownOutcome) {
		t.Fatal("outbox失败仍提交trace终态")
	}
}

func TestRecoveryPreservesObservationsWhenProviderContextEnds(t *testing.T) {
	m, s := setup(t)
	base := context.Background()
	record := insertRecoverable(t, s, "echo", "provider_a")
	ctx, cancel := context.WithCancel(base)
	defer cancel()
	reconciler := reconcileFunc(func(context.Context, []host.WorkRecord) ([]host.Observation, error) {
		cancel()
		return []host.Observation{{Work: record.ID, State: host.ObservationSucceeded, Evidence: evidence()}}, context.Canceled
	})
	if err := m.Recover(ctx, map[string]host.Reconciler{"echo": reconciler}); !errors.Is(err, context.Canceled) {
		t.Fatalf("未保留提供者上下文失败：%v", err)
	}
	got, err := m.Get(base, record.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != string(Succeeded) {
		t.Fatal("提供者部分错误丢弃已核实观察")
	}
}

func TestCancelledObservationPreservesExplicitNoSideEffectEvidence(t *testing.T) {
	m, s := setup(t)
	ctx := context.Background()
	record := insertRecoverable(t, s, "echo", "provider_a")
	reconciler := reconcileFunc(func(context.Context, []host.WorkRecord) ([]host.Observation, error) {
		return []host.Observation{{Work: record.ID, State: host.ObservationCancelled, Err: errs.New(errs.Cancelled, "confirmed_not_executed", "执行记录确认未发出副作用"), Evidence: &host.Evidence{Kind: host.EvidenceResultRecord, Reference: "echo:not-executed", ObservedAt: time.Now().UTC()}}}, nil
	})
	if err := m.Recover(ctx, map[string]host.Reconciler{"echo": reconciler}); err != nil {
		t.Fatal(err)
	}
	got, err := m.Get(ctx, record.ID)
	if err != nil {
		t.Fatal(err)
	}
	var result recoveryResult
	if err = json.Unmarshal(got.Result, &result); err != nil {
		t.Fatal(err)
	}
	if result.Err == nil || result.Err.SideEffect != errs.SideEffectNone || result.Evidence.Reference != "echo:not-executed" {
		t.Fatal("没有保留提供者明确且有记录支撑的无副作用结论")
	}
}
