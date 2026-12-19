package runtimefake

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/roles/runtime"
)

func TestScriptedRuntimeScenarios(t *testing.T) {
	resetAt := "2030-01-01T12:00:00Z"
	script := `{"scenarios":[` +
		`{"kind":"normal","text":"完成正常回合"},` +
		`{"kind":"approval","prompt":"是否允许写入？","text":"已批准"},` +
		`{"kind":"usage_limit","reset_at":"` + resetAt + `"},` +
		`{"kind":"background_pending","text":"回合结束后仍有后台工作"}` +
		`]}`
	path := filepath.Join(t.TempDir(), "script.json")
	if err := os.WriteFile(path, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	fake, err := NewFromFile(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	status, err := fake.Probe(ctx)
	if err != nil || !status.Ready {
		t.Fatalf("Probe = %+v, %v", status, err)
	}
	info := fake.Info()
	if !info.Caps.Threads.Read || !info.Caps.Turns.BackgroundWork || !info.Caps.Approvals.Questions || len(info.Caps.Approvals.NativeModes) != 0 {
		t.Fatalf("能力表与替身行为不符：%+v", info.Caps)
	}
	thread, err := fake.StartThread(ctx, runtime.ThreadSpec{})
	if err != nil {
		t.Fatal(err)
	}
	cursor := ""

	_, err = fake.StartTurn(ctx, thread, runtime.TurnInput{Message: runtime.Message{Role: "user", Text: "运行正常脚本"}})
	if err != nil {
		t.Fatal(err)
	}
	events, cursor := readSince(t, fake, thread, cursor)
	if !hasEvent(events, runtime.TurnTerminal, "completed") {
		t.Fatalf("正常 scenario 缺少 completed 终结事件：%+v", events)
	}

	_, err = fake.StartTurn(ctx, thread, runtime.TurnInput{})
	if err != nil {
		t.Fatal(err)
	}
	events, cursor = readSince(t, fake, thread, cursor)
	var request *runtime.Request
	for _, event := range events {
		if event.Type == runtime.RequestOpened {
			request = event.Request
		}
	}
	if request == nil || request.Kind != "approval" || request.Prompt != "是否允许写入？" {
		t.Fatalf("approval scenario 未发出请求：%+v", events)
	}
	observed, err := fake.Inspect(ctx, thread)
	if err != nil || observed.State != "waiting" || observed.Turn == nil {
		t.Fatalf("approval 请求未保留 waiting 状态：%+v, %v", observed, err)
	}
	if err := fake.Respond(ctx, request.Ref, runtime.Answer{OptionID: "allow_once"}); err != nil {
		t.Fatal(err)
	}
	resolved, cursor := readSince(t, fake, thread, cursor)
	if !hasEvent(resolved, runtime.RequestResolved, "") || !hasEvent(resolved, runtime.TurnTerminal, "completed") {
		t.Fatalf("审批回答未完成事件序列：%+v", resolved)
	}

	_, err = fake.StartTurn(ctx, thread, runtime.TurnInput{})
	if err != nil {
		t.Fatal(err)
	}
	usageEvents, cursor := readSince(t, fake, thread, cursor)
	foundUsageLimit := false
	for _, event := range usageEvents {
		if event.Type == runtime.TurnTerminal && event.Failure != nil && event.Failure.Kind == "usage_limit" && event.Failure.ResetAt != nil && event.Failure.ResetAt.Format(time.RFC3339) == resetAt {
			foundUsageLimit = true
		}
	}
	if !foundUsageLimit {
		t.Fatalf("usage_limit scenario 缺少失败分类或 reset_at：%+v", usageEvents)
	}

	_, err = fake.StartTurn(ctx, thread, runtime.TurnInput{})
	if err != nil {
		t.Fatal(err)
	}
	backgroundEvents, _ := readSince(t, fake, thread, cursor)
	if !hasPending(backgroundEvents, true) {
		t.Fatalf("background_pending scenario 未发出 pending=true：%+v", backgroundEvents)
	}
	observed, err = fake.Inspect(ctx, thread)
	if err != nil || !observed.BackgroundPending || observed.State != "running" {
		t.Fatalf("Inspect 未保留后台状态：%+v, %v", observed, err)
	}
	snapshot, err := fake.ReadThread(ctx, thread)
	if err != nil || len(snapshot.Turns) != 4 {
		t.Fatalf("ReadThread 未保留四个回合：%+v, %v", snapshot, err)
	}
	if _, err := fake.Events(ctx, thread, "unknown-cursor"); !hasCode(err, errs.Precondition) {
		t.Fatalf("无效 cursor 应返回 precondition，得到 %v", err)
	}
	if err := fake.EndThread(ctx, thread); err != nil {
		t.Fatal(err)
	}
	observed, err = fake.Inspect(ctx, thread)
	if err != nil || !observed.Alive || observed.BackgroundPending || observed.State != "ended" {
		t.Fatalf("EndThread 未关闭后台状态：%+v, %v", observed, err)
	}
}

func TestUnsupportedRuntimeMethodsAreExplicit(t *testing.T) {
	fake, err := New(Script{Scenarios: []Scenario{{Kind: "normal"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fake.StartThread(context.Background(), runtime.ThreadSpec{Policy: runtime.RuntimePolicy{Mode: "supervised"}}); !hasCode(err, errs.Precondition) {
		t.Fatalf("未声明的原生模式应返回 precondition，得到 %v", err)
	}
	thread, err := fake.StartThread(context.Background(), runtime.ThreadSpec{})
	if err != nil {
		t.Fatal(err)
	}
	turn := runtime.TurnRef{Thread: thread, ID: "trn_fake", NativeID: "runtime-fake:trn_fake"}
	_, forkErr := fake.ForkThread(context.Background(), thread, nil)
	_, exportErr := fake.ExportSession(context.Background(), thread, "")
	_, importErr := fake.ImportSession(context.Background(), "", runtime.SessionMeta{}, "")
	checks := []struct {
		name string
		err  error
		code errs.Code
	}{
		{name: "fork", err: forkErr, code: errs.Unavailable},
		{name: "rollback", err: fake.RollbackThread(context.Background(), thread, turn), code: errs.Precondition},
		{name: "steer", err: fake.SteerTurn(context.Background(), turn, runtime.Message{}), code: errs.Unavailable},
		{name: "interrupt", err: fake.InterruptTurn(context.Background(), turn), code: errs.Unavailable},
		{name: "export", err: exportErr, code: errs.Unavailable},
		{name: "import", err: importErr, code: errs.Unavailable},
	}
	for _, check := range checks {
		t.Run(check.name, func(t *testing.T) {
			if !hasCode(check.err, check.code) {
				t.Fatalf("应返回 %s，得到 %v", check.code, check.err)
			}
		})
	}
}

func readSince(t *testing.T, fake *Fake, thread runtime.ThreadRef, cursor string) ([]runtime.Event, string) {
	t.Helper()
	ch, err := fake.Events(context.Background(), thread, cursor)
	if err != nil {
		t.Fatal(err)
	}
	var events []runtime.Event
	for event := range ch {
		events = append(events, event)
	}
	if len(events) == 0 {
		return events, cursor
	}
	return events, events[len(events)-1].Cursor
}

func hasEvent(events []runtime.Event, kind, state string) bool {
	for _, event := range events {
		if event.Type == kind && (state == "" || event.State == state) {
			return true
		}
	}
	return false
}

func hasPending(events []runtime.Event, pending bool) bool {
	for _, event := range events {
		if event.Type == runtime.BackgroundUpdated && event.Pending != nil && *event.Pending == pending {
			return true
		}
	}
	return false
}

func hasCode(err error, code errs.Code) bool {
	var runtimeErr *errs.Error
	return errors.As(err, &runtimeErr) && runtimeErr.Code == code
}
