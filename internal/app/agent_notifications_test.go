package app

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/dispatch"
	"github.com/wqfc09/unimi/core/core/obs"
	"github.com/wqfc09/unimi/core/core/registry"
	"github.com/wqfc09/unimi/plugins/agent"
	"github.com/wqfc09/unimi/plugins/collaboration-collab"
)

func TestAgentNoticesRouteFilterDeduplicateAndCommitWithCursor(t *testing.T) {
	f := newScopeFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	authenticator, err := NewLocalAuthenticator(ctx, f.state, "node_test")
	if err != nil {
		t.Fatal(err)
	}
	principal, err := authenticator.Authenticate(httptest.NewRequest(http.MethodGet, "/", nil))
	if err != nil {
		t.Fatal(err)
	}
	ctx = authz.WithPrincipal(ctx, principal)
	session, err := authz.NewSessions(f.state, "node_test").Start(ctx, authz.SessionStartInput{Workspace: "ws_a"})
	if err != nil {
		t.Fatal(err)
	}
	agents, inbox := agent.New(agent.Config{}), &collab.Module{}
	recorder := obs.New(f.state.DB(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	dispatcher := dispatch.New(f.state.DB(), recorder, "node_test", authz.LocalPolicy{})
	reg := registry.New(f.state, dispatcher, registry.Options{})
	if err := reg.Load(ctx, agents, inbox); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close(context.Background()) })
	f.dispatcher = dispatcher
	thread := string(ids.NewThread())
	for _, statement := range []string{
		`INSERT INTO p_agent_runtime_instance(id,driver,node,label,enabled) VALUES('rti_notice','pi','node_test','fixture',1)`,
		`INSERT INTO p_agent_identity(id,label,instance,workspace,mode,created_at) VALUES('agt_notice','fixture','rti_notice','ws_a','fixture',1)`,
	} {
		if _, err := f.state.DB().ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.state.DB().ExecContext(ctx, `INSERT INTO op_log(id,name,node,entry,principal,client,started_at) VALUES('op_notice','agent.thread.start','node_test','cli',?,?,1)`, principal.ID, principal.Client); err != nil {
		t.Fatal(err)
	}
	if _, err := f.state.DB().ExecContext(ctx, `INSERT INTO work(id,op,name,plugin,principal,workspace,state,config_version,created_at,updated_at) VALUES('w_notice','op_notice','agent.thread.start','agent',?,'ws_a','running',1,1,1)`, principal.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.state.DB().ExecContext(ctx, `INSERT INTO p_agent_thread(id,identity,instance,node,workspace,state,work,started_at,creator_ref) VALUES(?,'agt_notice','rti_notice','node_test','ws_a','idle','w_notice',1,?)`, thread, session.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.state.DB().ExecContext(ctx, `INSERT INTO p_agent_turn(id,thread,ordinal,input_ref,state) VALUES('trn_notice',?,1,'itm_input','completed')`, thread); err != nil {
		t.Fatal(err)
	}
	if _, err := f.state.DB().ExecContext(ctx, `INSERT INTO p_agent_item(id,turn,ordinal,kind,status,data,created_at) VALUES('itm_thinking','trn_notice',1,'reasoning','done','{"text":"private thinking"}',1),('itm_message','trn_notice',2,'assistant_message','done','{"text":"message full text","result":"tool output"}',1)`); err != nil {
		t.Fatal(err)
	}
	// 真实宿主只能复用当前事务；另借数据库连接会超过本测试的截止时间。
	f.state.DB().SetMaxOpenConns(1)
	thinkingEvent, messageEvent := ids.NewEvent(), ids.NewEvent()
	emit := func(id ids.EventID, kind, ref, state string) {
		t.Helper()
		data := marshalPluginParameters(t, map[string]string{"thread": thread, "ref": ref, "state": state, "text": "message full text", "thinking": "private thinking", "output": "tool output"})
		if err := f.state.Emit(ctx, event.Event{ID: id, Type: kind, Resource: thread, Data: data}); err != nil {
			t.Fatal(err)
		}
	}
	messageID := func(id ids.EventID) string { return "msg_" + strings.TrimPrefix(string(id), "ev_") }
	emit(thinkingEvent, event.AgentItemAdded, "itm_thinking", "done")
	emit(messageEvent, event.AgentItemAdded, "itm_message", "done")
	if count, err := deliverAgentNotices(ctx, f.state, inbox); err != nil || count != 2 {
		t.Fatalf("initial source batch: count=%d err=%v", count, err)
	}
	listed := f.call(t, ctx, "inbox.list", collab.ListInput{Limit: 50}, "")
	if listed.Err != nil {
		t.Fatal(listed.Err)
	}
	items := listed.Data.(collab.ListOutput).Messages
	if len(items) != 1 {
		t.Fatalf("thinking was delivered or message was lost: %+v", items)
	}
	message := items[0]
	if message.ID != messageID(messageEvent) || message.ToRef != principal.ID || message.FromRef != thread || message.ThreadRef == nil || *message.ThreadRef != thread || message.Kind != "notice" {
		t.Fatalf("notice did not route to creator Session's original user: %+v", message)
	}
	if len(message.Body) != 6 || message.Body["thread"] != thread || message.Body["event_type"] != event.AgentItemAdded || message.Body["ref"] != "itm_message" || message.Body["state"] != "done" || message.Body["work"] != "w_notice" || message.Body["workspace"] != "ws_a" {
		t.Fatalf("notice leaked payload or lost reference metadata: %+v", message.Body)
	}
	acked := f.call(t, ctx, "inbox.ack", collab.AckInput{Message: message.ID}, "")
	if acked.Err != nil {
		t.Fatal(acked.Err)
	}
	processedAt := acked.Data.(collab.AckOutput).ProcessedAt
	// 重放同一个源事件，证明去重由映射的 msg_ 保证，不依赖游标恰好只读一次。
	var thinkingRowID int64
	if err := f.state.DB().QueryRowContext(ctx, `SELECT rowid FROM outbox WHERE id=?`, thinkingEvent).Scan(&thinkingRowID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.state.DB().ExecContext(ctx, `UPDATE agent_notification_cursor SET last_rowid=? WHERE consumer='agent:creator-inbox'`, thinkingRowID); err != nil {
		t.Fatal(err)
	}
	if count, err := deliverAgentNotices(ctx, f.state, inbox); err != nil || count != 1 {
		t.Fatalf("same source replay: count=%d err=%v", count, err)
	}
	var receipts int
	var savedProcessed int64
	if err := f.state.DB().QueryRowContext(ctx, `SELECT count(*),max(processed_at) FROM p_inbox_receipt WHERE message=?`, message.ID).Scan(&receipts, &savedProcessed); err != nil || receipts != 1 || savedProcessed != processedAt {
		t.Fatalf("replay duplicated or reset receipt: count=%d processed=%d err=%v", receipts, savedProcessed, err)
	}

	retryEvent := ids.NewEvent()
	emit(retryEvent, event.AgentThreadChanged, thread, "waiting")
	if _, err := f.state.DB().ExecContext(ctx, `CREATE TRIGGER p_test_notice_cursor_failure BEFORE UPDATE ON agent_notification_cursor WHEN NEW.consumer='agent:creator-inbox' BEGIN SELECT RAISE(ABORT,'notice cursor failure'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := deliverAgentNotices(ctx, f.state, inbox); err == nil || !strings.Contains(err.Error(), "notice cursor failure") {
		t.Fatalf("cursor failure did not abort delivery: %v", err)
	}
	var messages int
	if err := f.state.DB().QueryRowContext(ctx, `SELECT count(*) FROM p_inbox_message WHERE id=?`, messageID(retryEvent)).Scan(&messages); err != nil || messages != 0 {
		t.Fatalf("cursor failure committed message: count=%d err=%v", messages, err)
	}
	if err := f.state.DB().QueryRowContext(ctx, `SELECT count(*) FROM p_inbox_receipt WHERE message=?`, messageID(retryEvent)).Scan(&receipts); err != nil || receipts != 0 {
		t.Fatalf("cursor failure committed receipt: count=%d err=%v", receipts, err)
	}
	var last, messageRowID int64
	if err := f.state.DB().QueryRowContext(ctx, `SELECT last_rowid FROM agent_notification_cursor WHERE consumer='agent:creator-inbox'`).Scan(&last); err != nil {
		t.Fatal(err)
	}
	if err := f.state.DB().QueryRowContext(ctx, `SELECT rowid FROM outbox WHERE id=?`, messageEvent).Scan(&messageRowID); err != nil || last != messageRowID {
		t.Fatalf("cursor failure moved cursor: last=%d want=%d err=%v", last, messageRowID, err)
	}
	if _, err := f.state.DB().ExecContext(ctx, `DROP TRIGGER p_test_notice_cursor_failure`); err != nil {
		t.Fatal(err)
	}
	if count, err := deliverAgentNotices(ctx, f.state, inbox); err != nil || count != 1 {
		t.Fatalf("retry after cursor failure: count=%d err=%v", count, err)
	}
	if err := f.state.DB().QueryRowContext(ctx, `SELECT count(*) FROM p_inbox_message m JOIN p_inbox_receipt r ON r.message=m.id WHERE m.id=? AND r.recipient=?`, messageID(retryEvent), principal.ID).Scan(&messages); err != nil || messages != 1 {
		t.Fatalf("retry did not commit notice and receipt: count=%d err=%v", messages, err)
	}
	var retryRowID int64
	if err := f.state.DB().QueryRowContext(ctx, `SELECT rowid FROM outbox WHERE id=?`, retryEvent).Scan(&retryRowID); err != nil {
		t.Fatal(err)
	}
	if err := f.state.DB().QueryRowContext(ctx, `SELECT last_rowid FROM agent_notification_cursor WHERE consumer='agent:creator-inbox'`).Scan(&last); err != nil || last != retryRowID {
		t.Fatalf("retry did not advance cursor: last=%d want=%d err=%v", last, retryRowID, err)
	}
	var globalDelivered int
	if err := f.state.DB().QueryRowContext(ctx, `SELECT count(*) FROM outbox WHERE id IN (?,?,?) AND delivered_at IS NOT NULL`, thinkingEvent, messageEvent, retryEvent).Scan(&globalDelivered); err != nil || globalDelivered != 0 {
		t.Fatalf("creator consumer acknowledged global outbox: count=%d err=%v", globalDelivered, err)
	}
	if result := dispatcher.Call(ctx, op.Request{Name: "inbox.list", Args: marshalPluginParameters(t, collab.ListInput{Limit: 50})}); result.Err != nil || len(result.Data.(collab.ListOutput).Messages) != 1 {
		t.Fatalf("retry notice is not the only pending item: %+v", result)
	}
}
