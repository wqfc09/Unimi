package collab

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
)

func TestAgentNoticeDuplicatePreservesAckAndOuterTransaction(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t, filepath.Join(t.TempDir(), "notice.db"))
	owner, thread := string(ids.NewPrincipal()), string(ids.NewThread())
	m := provision(t, db, owner)
	id := "msg_" + strings.TrimPrefix(string(ids.NewEvent()), "ev_")
	body := AgentNoticeBody{EventType: event.AgentItemAdded, Ref: "itm_reference", State: "done", Workspace: "ws_local"}
	if err := m.DeliverAgentNotice(ctx, id, owner, thread, body); err != nil {
		t.Fatal(err)
	}
	acked, err := m.ack(ctx, AckInput{Message: id}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.DeliverAgentNotice(ctx, id, owner, thread, body); err != nil {
		t.Fatal(err)
	}
	listed, err := m.list(ctx, ListInput{Limit: 50, IncludeProcessed: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	items := listed.(ListOutput).Messages
	if len(items) != 1 || items[0].ProcessedAt == nil || *items[0].ProcessedAt != acked.(AckOutput).ProcessedAt || items[0].Kind != "notice" || items[0].FromRef != thread || items[0].ThreadRef == nil || *items[0].ThreadRef != thread || items[0].Body["thread"] != thread || items[0].Body["ref"] != body.Ref {
		t.Fatalf("duplicate reset receipt or changed source: %+v", items)
	}
	var count int
	if err := db.QueryRow(`SELECT count(*) FROM p_inbox_receipt WHERE message=?`, id).Scan(&count); err != nil || count != 1 {
		t.Fatalf("duplicate created another receipt: %d %v", count, err)
	}
	m.store = noticeTxStore{testStore{db: db}}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	outer := context.WithValue(ctx, noticeTestTxKey{}, tx)
	rolledBackID := string(ids.NewInboxMessage())
	if err := m.DeliverAgentNotice(outer, rolledBackID, owner, thread, body); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM p_inbox_message WHERE id=?`, rolledBackID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("delivery committed outside outer transaction: %d %v", count, err)
	}
}

func TestAgentInboxRecipientsAreIsolatedAndSendRemainsHuman(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t, filepath.Join(t.TempDir(), "notice.db"))
	owner := string(ids.NewPrincipal())
	a, b, child := string(ids.NewThread()), string(ids.NewThread()), string(ids.NewThread())
	makeModule := func(thread string) *Module {
		m := &Module{}
		if err := m.Provision(ctx, &testHost{store: testStore{db: db}, principal: owner, agentThread: thread}); err != nil {
			t.Fatal(err)
		}
		return m
	}
	modules := []*Module{makeModule(""), makeModule(a), makeModule(b)}
	messageIDs := []string{string(ids.NewInboxMessage()), string(ids.NewInboxMessage()), string(ids.NewInboxMessage())}
	for i, recipient := range []string{owner, a, b} {
		if err := modules[0].DeliverAgentNotice(ctx, messageIDs[i], recipient, child, AgentNoticeBody{EventType: event.AgentThreadChanged, State: "idle"}); err != nil {
			t.Fatal(err)
		}
	}
	for i, m := range modules {
		var input ListInput
		if err := json.Unmarshal([]byte(`{"limit":50,"recipient":"`+b+`","agent_thread":"`+b+`"}`), &input); err != nil {
			t.Fatal(err)
		}
		listed, err := m.list(ctx, input, nil)
		if err != nil || len(listed.(ListOutput).Messages) != 1 || listed.(ListOutput).Messages[0].ID != messageIDs[i] {
			t.Fatalf("recipient %d read another inbox: %+v %v", i, listed, err)
		}
		for j, id := range messageIDs {
			_, err := m.ack(ctx, AckInput{Message: id}, nil)
			if i == j && err != nil || i != j && errorCode(err) != errs.NotFound {
				t.Fatalf("recipient %d ack %d: %v", i, j, err)
			}
		}
	}
	created, err := modules[1].send(ctx, SendInput{Body: map[string]any{"reason": "human decision"}}, nil)
	if err != nil || created.(SendOutput).Message.FromRef != owner || created.(SendOutput).Message.ToRef != owner || created.(SendOutput).Message.Kind != "decision_request" {
		t.Fatalf("Agent Caller changed ordinary send semantics: %+v %v", created, err)
	}
	noUser := &Module{}
	if err := noUser.Provision(ctx, &testHost{store: testStore{db: db}, agentThread: a}); err != nil {
		t.Fatal(err)
	}
	if _, err := noUser.list(ctx, ListInput{Limit: 50}, nil); errorCode(err) != errs.PermissionDenied {
		t.Fatalf("Agent thread substituted for user identity: %v", err)
	}
}

func TestAgentNoticeSameIDRejectsChangedOwnershipAndMetadata(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t, filepath.Join(t.TempDir(), "notice.db"))
	owner, child := string(ids.NewPrincipal()), string(ids.NewThread())
	m := provision(t, db, owner)
	id := string(ids.NewInboxMessage())
	body := AgentNoticeBody{EventType: event.AgentTurnChanged, Ref: string(ids.NewTurn()), State: "idle"}
	if err := m.DeliverAgentNotice(ctx, id, owner, child, body); err != nil {
		t.Fatal(err)
	}
	changed := body
	changed.State = "running"
	for _, test := range []struct {
		recipient, thread string
		body              AgentNoticeBody
	}{
		{string(ids.NewPrincipal()), child, body},
		{owner, string(ids.NewThread()), body},
		{owner, child, changed},
	} {
		if err := m.DeliverAgentNotice(ctx, id, test.recipient, test.thread, test.body); errorCode(err) != errs.Conflict {
			t.Fatalf("same source event changed ownership or data: %v", err)
		}
	}
	var receipts int
	if err := db.QueryRow(`SELECT count(*) FROM p_inbox_receipt WHERE message=?`, id).Scan(&receipts); err != nil || receipts != 1 {
		t.Fatalf("conflict created another receipt: %d %v", receipts, err)
	}
}

type noticeTestTxKey struct{}
type noticeTxStore struct{ testStore }

func (s noticeTxStore) Tx(ctx context.Context, fn func(host.Tx) error) error {
	if tx, ok := ctx.Value(noticeTestTxKey{}).(*sql.Tx); ok {
		return fn(testTx{tx: tx})
	}
	return s.testStore.Tx(ctx, fn)
}
