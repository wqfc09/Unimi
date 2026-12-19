// Package runtimefake 提供由 JSON 脚本驱动的 agent.runtime@1 契约测试替身。
package runtimefake

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/roles/runtime"
)

const instanceName = "runtime-fake"

// Script 是按 StartTurn 顺序消费的确定性脚本。
type Script struct {
	Scenarios []Scenario `json:"scenarios"`
}

// Scenario 描述一次回合及其终态。
type Scenario struct {
	Kind    string `json:"kind"`
	Text    string `json:"text,omitempty"`
	Prompt  string `json:"prompt,omitempty"`
	ResetAt string `json:"reset_at,omitempty"`
	resetAt time.Time
}

type turnState struct {
	ref           runtime.TurnRef
	snapshotIndex int
}

type pendingRequest struct {
	request  runtime.Request
	scenario Scenario
	turn     turnState
}

type threadState struct {
	ref               runtime.ThreadRef
	state             string
	backgroundPending bool
	active            *turnState
	requests          map[string]pendingRequest
	turns             []runtime.TurnSnapshot
	events            []runtime.Event
}

// Fake 实现 runtime.Runtime，所有状态只保存在进程内存中。
type Fake struct {
	mu        sync.Mutex
	scenarios []Scenario
	step      int
	threads   map[string]*threadState
}

// New 校验测试脚本并创建空状态的 runtime-fake 实例。
func New(script Script) (*Fake, error) {
	if len(script.Scenarios) == 0 {
		return nil, fmt.Errorf("runtime-fake 脚本至少需要一个 scenario")
	}
	scenarios := append([]Scenario(nil), script.Scenarios...)
	for i := range scenarios {
		scenario := &scenarios[i]
		switch scenario.Kind {
		case "normal", "background_pending":
		case "approval":
			if strings.TrimSpace(scenario.Prompt) == "" {
				return nil, fmt.Errorf("scenarios[%d] approval 需要 prompt", i)
			}
		case "usage_limit":
			resetAt, err := time.Parse(time.RFC3339, scenario.ResetAt)
			if err != nil {
				return nil, fmt.Errorf("scenarios[%d] usage_limit 的 reset_at 必须是 RFC3339 时间：%w", i, err)
			}
			scenario.resetAt = resetAt
		default:
			return nil, fmt.Errorf("scenarios[%d] kind 不支持：%q", i, scenario.Kind)
		}
	}
	return &Fake{scenarios: scenarios, threads: make(map[string]*threadState)}, nil
}

// NewFromFile 从 JSON 文件读取脚本；不会读取用户 Home 或真实运行时配置。
func NewFromFile(path string) (*Fake, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取 runtime-fake 脚本 %s 失败：%w", path, err)
	}
	var script Script
	if err := json.Unmarshal(data, &script); err != nil {
		return nil, fmt.Errorf("解析 runtime-fake 脚本 %s 失败：%w", path, err)
	}
	return New(script)
}

var _ runtime.Runtime = (*Fake)(nil)

// Info 只声明内存状态和脚本事件确实支持的能力；原生安全模式保持为空。
func (*Fake) Info() runtime.Info {
	var caps runtime.Caps
	caps.Approvals.NativeModes = []string{}
	caps.Threads.Read = true
	caps.Threads.MultiplePerProcess = true
	caps.Turns.BackgroundWork = true
	caps.Approvals.Questions = true
	return runtime.Info{Name: instanceName, Version: "0.1.0", Caps: caps}
}

// Probe 只返回替身可用状态，不启动线程或运行脚本。
func (*Fake) Probe(ctx context.Context) (runtime.Status, error) {
	if err := contextError(ctx); err != nil {
		return runtime.Status{}, err
	}
	return runtime.Status{Ready: true}, nil
}

// StartThread 建立内存线程；非空原生权限模式会被拒绝，因为替身没有安全执行器。
func (f *Fake) StartThread(ctx context.Context, spec runtime.ThreadSpec) (runtime.ThreadRef, error) {
	if err := contextError(ctx); err != nil {
		return runtime.ThreadRef{}, err
	}
	if spec.Policy.Mode != "" {
		return runtime.ThreadRef{}, errs.New(errs.Precondition, "native_mode_unsupported", "runtime-fake 不提供原生权限模式")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	id := ids.NewThread()
	ref := runtime.ThreadRef{Instance: instanceName, ID: string(id), NativeID: instanceName + ":" + string(id)}
	thread := &threadState{ref: ref, state: "idle", requests: make(map[string]pendingRequest)}
	f.threads[ref.ID] = thread
	f.appendEvent(thread, runtime.ThreadUpdated, nil, "idle", nil, nil, nil, nil)
	return ref, nil
}

// ResumeThread 恢复本进程仍在内存中的线程；进程重启后的状态不持久化。
func (f *Fake) ResumeThread(ctx context.Context, ref runtime.ThreadRef) (runtime.ThreadRef, error) {
	if err := contextError(ctx); err != nil {
		return runtime.ThreadRef{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	thread := f.thread(ref)
	if thread == nil || thread.state == "ended" {
		return runtime.ThreadRef{}, errs.New(errs.Unavailable, "resume_failed", "runtime-fake 中找不到可恢复的线程")
	}
	return thread.ref, nil
}

// ReadThread 返回线程的内存快照。
func (f *Fake) ReadThread(ctx context.Context, ref runtime.ThreadRef) (runtime.ThreadSnapshot, error) {
	if err := contextError(ctx); err != nil {
		return runtime.ThreadSnapshot{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	thread := f.thread(ref)
	if thread == nil {
		return runtime.ThreadSnapshot{}, errs.New(errs.NotFound, "thread_not_found", "runtime-fake 找不到线程")
	}
	turns := append([]runtime.TurnSnapshot(nil), thread.turns...)
	for i := range turns {
		turns[i].Items = append([]runtime.Item(nil), turns[i].Items...)
	}
	return runtime.ThreadSnapshot{Thread: thread.ref, State: thread.state, Turns: turns}, nil
}

// ForkThread 不伪造线程分叉能力。
func (*Fake) ForkThread(context.Context, runtime.ThreadRef, *runtime.TurnRef) (runtime.ThreadRef, error) {
	return runtime.ThreadRef{}, unsupported("fork_unsupported", "runtime-fake 不支持线程分叉")
}

// RollbackThread 不伪造回滚能力。
func (*Fake) RollbackThread(context.Context, runtime.ThreadRef, runtime.TurnRef) error {
	return errs.New(errs.Precondition, "rollback_unsupported", "runtime-fake 不支持回滚")
}

// EndThread 结束线程并关闭未决请求与后台状态。
func (f *Fake) EndThread(ctx context.Context, ref runtime.ThreadRef) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	thread := f.thread(ref)
	if thread == nil {
		return errs.New(errs.NotFound, "thread_not_found", "runtime-fake 找不到线程")
	}
	for id, pending := range thread.requests {
		request := pending.request
		f.appendEvent(thread, runtime.RequestResolved, &pending.turn.ref, "cancelled", nil, &request, nil, nil)
		delete(thread.requests, id)
	}
	if thread.active != nil {
		f.finishTurn(thread, *thread.active, "cancelled", nil)
	}
	if thread.backgroundPending {
		f.appendEvent(thread, runtime.BackgroundUpdated, nil, "", nil, nil, nil, boolPointer(false))
		thread.backgroundPending = false
	}
	thread.state = "ended"
	f.appendEvent(thread, runtime.ThreadUpdated, nil, "ended", nil, nil, nil, nil)
	return nil
}

// StartTurn 按脚本顺序产生一组确定性事件。
func (f *Fake) StartTurn(ctx context.Context, ref runtime.ThreadRef, in runtime.TurnInput) (runtime.TurnRef, error) {
	if err := contextError(ctx); err != nil {
		return runtime.TurnRef{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	thread := f.thread(ref)
	if thread == nil {
		return runtime.TurnRef{}, errs.New(errs.NotFound, "thread_not_found", "runtime-fake 找不到线程")
	}
	if thread.state == "ended" {
		return runtime.TurnRef{}, errs.New(errs.Precondition, "thread_ended", "已结束的线程不能开始回合")
	}
	if thread.active != nil || thread.backgroundPending {
		return runtime.TurnRef{}, errs.New(errs.Precondition, "thread_busy", "线程仍有未完成的请求或后台工作")
	}
	if f.step >= len(f.scenarios) {
		return runtime.TurnRef{}, errs.New(errs.Precondition, "script_exhausted", "runtime-fake 脚本已用完")
	}
	scenario := f.scenarios[f.step]
	f.step++
	turnID := ids.NewTurn()
	turn := runtime.TurnRef{Thread: thread.ref, ID: string(turnID), NativeID: instanceName + ":" + string(turnID)}
	active := turnState{ref: turn, snapshotIndex: len(thread.turns)}
	thread.turns = append(thread.turns, runtime.TurnSnapshot{Turn: turn, State: "running"})
	thread.active = &active
	thread.state = "running"
	f.appendEvent(thread, runtime.ThreadUpdated, &turn, "running", nil, nil, nil, nil)
	f.appendEvent(thread, runtime.TurnStarted, &turn, "running", nil, nil, nil, nil)

	switch scenario.Kind {
	case "normal":
		f.appendItem(thread, active, scenario.Text)
		f.finishTurn(thread, active, "completed", nil)
	case "approval":
		requestID := ids.NewApproval()
		request := runtime.Request{Ref: runtime.RequestRef{Thread: thread.ref, ID: string(requestID)}, Kind: "approval", Prompt: scenario.Prompt,
			Options: []runtime.Option{{ID: "allow_once", Label: "允许一次"}, {ID: "deny", Label: "拒绝"}}}
		thread.state = "waiting"
		thread.turns[active.snapshotIndex].State = "waiting"
		thread.requests[request.Ref.ID] = pendingRequest{request: request, scenario: scenario, turn: active}
		f.appendEvent(thread, runtime.RequestOpened, &turn, "", nil, &request, nil, nil)
		f.appendEvent(thread, runtime.ThreadUpdated, nil, "waiting", nil, nil, nil, nil)
	case "usage_limit":
		failure := runtime.Failure{Kind: "usage_limit", Message: "脚本指定的用量上限", ResetAt: &scenario.resetAt}
		f.finishTurn(thread, active, "failed", &failure)
	case "background_pending":
		f.appendItem(thread, active, scenario.Text)
		thread.turns[active.snapshotIndex].State = "completed"
		f.appendEvent(thread, runtime.TurnTerminal, &turn, "completed", nil, nil, nil, nil)
		thread.active = nil
		thread.backgroundPending = true
		thread.state = "running"
		f.appendEvent(thread, runtime.BackgroundUpdated, nil, "", nil, nil, nil, boolPointer(true))
		f.appendEvent(thread, runtime.ThreadUpdated, nil, "running", nil, nil, nil, nil)
	}
	return turn, nil
}

// SteerTurn 不伪造运行中插话能力。
func (*Fake) SteerTurn(context.Context, runtime.TurnRef, runtime.Message) error {
	return unsupported("steer_unsupported", "runtime-fake 不支持运行中插话")
}

// InterruptTurn 不伪造对真实执行器的中断能力。
func (*Fake) InterruptTurn(context.Context, runtime.TurnRef) error {
	return unsupported("interrupt_unsupported", "runtime-fake 不支持回合中断")
}

// Respond 完成脚本生成的审批请求；回答选项使用原始 OptionID。
func (f *Fake) Respond(ctx context.Context, ref runtime.RequestRef, ans runtime.Answer) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	thread := f.thread(ref.Thread)
	if thread == nil {
		return errs.New(errs.NotFound, "thread_not_found", "runtime-fake 找不到线程")
	}
	pending, ok := thread.requests[ref.ID]
	if !ok {
		return errs.New(errs.Precondition, "request_not_open", "请求已关闭或不属于此线程")
	}
	if ans.OptionID != "allow_once" && ans.OptionID != "deny" {
		return errs.New(errs.InvalidInput, "request_option_unknown", "回答选项 ID 不在请求提供的选项中")
	}
	request := pending.request
	f.appendEvent(thread, runtime.RequestResolved, &pending.turn.ref, "", nil, &request, nil, nil)
	delete(thread.requests, ref.ID)
	if ans.OptionID == "allow_once" {
		f.appendItem(thread, pending.turn, pending.scenario.Text)
		f.finishTurn(thread, pending.turn, "completed", nil)
	} else {
		f.finishTurn(thread, pending.turn, "interrupted", nil)
	}
	return nil
}

// Events 返回当前游标之后的有限快照；后续事件用最后一个 cursor 再次读取。
func (f *Fake) Events(ctx context.Context, ref runtime.ThreadRef, cursor string) (<-chan runtime.Event, error) {
	if err := contextError(ctx); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	thread := f.thread(ref)
	if thread == nil {
		return nil, errs.New(errs.NotFound, "thread_not_found", "runtime-fake 找不到线程")
	}
	start := 0
	if cursor != "" {
		found := false
		for i, event := range thread.events {
			if event.Cursor == cursor {
				start = i + 1
				found = true
				break
			}
		}
		if !found {
			return nil, errs.New(errs.Precondition, "event_cursor_unknown", "事件游标不属于此线程")
		}
	}
	events := append([]runtime.Event(nil), thread.events[start:]...)
	ch := make(chan runtime.Event, len(events))
	for _, event := range events {
		ch <- event
	}
	close(ch)
	return ch, nil
}

// Inspect 返回实际内存线程状态与脚本声明的后台标志。
func (f *Fake) Inspect(ctx context.Context, ref runtime.ThreadRef) (runtime.Observed, error) {
	if err := contextError(ctx); err != nil {
		return runtime.Observed{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	thread := f.thread(ref)
	if thread == nil {
		return runtime.Observed{}, errs.New(errs.NotFound, "thread_not_found", "runtime-fake 找不到线程")
	}
	observed := runtime.Observed{Alive: true, State: thread.state, BackgroundPending: thread.backgroundPending}
	if thread.active != nil {
		turn := thread.active.ref
		observed.Turn = &turn
	}
	return observed, nil
}

// ExportSession 明确报告会话导出能力不可用。
func (*Fake) ExportSession(context.Context, runtime.ThreadRef, string) (runtime.SessionMeta, error) {
	return runtime.SessionMeta{}, unsupported("session_export_unsupported", "runtime-fake 不支持会话导出")
}

// ImportSession 明确报告会话导入能力不可用。
func (*Fake) ImportSession(context.Context, string, runtime.SessionMeta, string) (runtime.ThreadRef, error) {
	return runtime.ThreadRef{}, unsupported("session_import_unsupported", "runtime-fake 不支持会话导入")
}

func (f *Fake) thread(ref runtime.ThreadRef) *threadState {
	thread := f.threads[ref.ID]
	if thread == nil || thread.ref != ref {
		return nil
	}
	return thread
}

func (f *Fake) appendItem(thread *threadState, turn turnState, text string) {
	item := runtime.Item{ID: turn.ref.ID + "/item/1", Kind: "message", Text: text}
	thread.turns[turn.snapshotIndex].Items = append(thread.turns[turn.snapshotIndex].Items, item)
	f.appendEvent(thread, runtime.TurnItem, &turn.ref, "", &item, nil, nil, nil)
}

func (f *Fake) finishTurn(thread *threadState, turn turnState, state string, failure *runtime.Failure) {
	thread.turns[turn.snapshotIndex].State = state
	f.appendEvent(thread, runtime.TurnTerminal, &turn.ref, state, nil, nil, failure, nil)
	thread.active = nil
	thread.state = "idle"
	f.appendEvent(thread, runtime.ThreadUpdated, nil, "idle", nil, nil, nil, nil)
}

func (f *Fake) appendEvent(thread *threadState, eventType string, turn *runtime.TurnRef, state string, item *runtime.Item, request *runtime.Request, failure *runtime.Failure, pending *bool) {
	event := runtime.Event{Type: eventType, Cursor: thread.ref.ID + ":" + strconv.Itoa(len(thread.events)+1), At: time.Now().UTC(), Thread: thread.ref,
		Turn: turn, State: state, Item: item, Request: request, Failure: failure, Pending: pending}
	thread.events = append(thread.events, event)
}

func contextError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return errs.Wrap(err, errs.Cancelled, "runtime_fake_cancelled", "运行时调用已取消")
	}
	return nil
}

func unsupported(reason, message string) error {
	return errs.New(errs.Unavailable, reason, message)
}

func boolPointer(value bool) *bool { return &value }
