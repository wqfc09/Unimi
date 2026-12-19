package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"sort"
	"testing"

	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/roles/runtime"
	runtimefake "github.com/wqfc09/unimi/plugins/testing-runtime-fake"
)

func TestItemListPaginationAndToolResultProjection(t *testing.T) {
	ctx := context.Background()
	fake, err := runtimefake.New(runtimefake.Script{Scenarios: []runtimefake.Scenario{{Kind: "normal"}}})
	if err != nil {
		t.Fatal(err)
	}
	db, _, m, thread := fixture(t, fake)
	rows := seedListItems(t, db, thread)
	visible := make([]AgentItem, 0, len(rows))
	for _, row := range rows {
		if row.Kind != "reasoning" {
			visible = append(visible, row)
		}
	}
	sort.Slice(visible, func(i, j int) bool { return visible[i].ID < visible[j].ID })

	first, err := m.itemList(ctx, ItemListInput{Thread: thread, Limit: 2}, nil)
	if err != nil {
		t.Fatal(err)
	}
	page1 := first.(ItemListOutput)
	if len(page1.Items) != 2 || page1.Items[0].ID != visible[0].ID || page1.Items[1].ID != visible[1].ID || page1.NextCursor != visible[1].ID {
		t.Fatalf("首屏游标未按过滤后的 limit+1 计算: %+v", page1)
	}
	second, err := m.itemList(ctx, ItemListInput{Thread: thread, Limit: 2, Cursor: page1.NextCursor}, nil)
	if err != nil {
		t.Fatal(err)
	}
	page2 := second.(ItemListOutput)
	if len(page2.Items) != 2 || page2.Items[0].ID != visible[2].ID || page2.Items[1].ID != visible[3].ID || page2.NextCursor != visible[3].ID {
		t.Fatalf("第二页重复、遗漏或游标错误: %+v", page2)
	}
	third, err := m.itemList(ctx, ItemListInput{Thread: thread, Limit: 2, Cursor: page2.NextCursor}, nil)
	if err != nil {
		t.Fatal(err)
	}
	page3 := third.(ItemListOutput)
	if len(page3.Items) != 2 || page3.Items[0].ID != visible[4].ID || page3.Items[1].ID != visible[5].ID || page3.NextCursor != "" {
		t.Fatalf("尾页或游标错误: %+v", page3)
	}
	all := append(append(append([]AgentItem{}, page1.Items...), page2.Items...), page3.Items...)
	for i, item := range all {
		if item.Kind == "reasoning" || (i > 0 && all[i-1].ID >= item.ID) {
			t.Fatalf("分页含思维项或未按 ID 升序: %+v", all)
		}
	}

	if page1.Items[0].TurnOrdinal != visible[0].TurnOrdinal || page1.Items[0].Ordinal != visible[0].Ordinal {
		t.Fatalf("回合或 item 序号未投影: got=%+v want=%+v", page1.Items[0], visible[0])
	}
	if page1.Items[0].Status == nil || *page1.Items[0].Status != "done" || page1.Items[0].CreatedAt != visible[0].CreatedAt {
		t.Fatalf("item 状态或创建时间未投影: %+v", page1.Items[0])
	}
	filteredCursor, err := m.itemList(ctx, ItemListInput{Thread: thread, Limit: 2, Cursor: rows[1].ID}, nil)
	if err != nil {
		t.Fatal(err)
	}
	filteredPage := filteredCursor.(ItemListOutput)
	if len(filteredPage.Items) != 2 || filteredPage.Items[0].ID != visible[1].ID || filteredPage.Items[1].ID != visible[2].ID || filteredPage.NextCursor != visible[2].ID {
		t.Fatalf("reasoning 游标导致可见消息遗漏或游标偏移: %+v", filteredPage)
	}
	userItem := findAgentItem(t, visible, "user_message")
	listedUser := findAgentItem(t, all, "user_message")
	if string(listedUser.Data) != string(userItem.Data) {
		t.Fatalf("普通用户消息 data 被改写: got=%s want=%s", listedUser.Data, userItem.Data)
	}
	assistant := findAgentItem(t, all, "assistant_message")
	var assistantData runtime.Item
	if err = json.Unmarshal(assistant.Data, &assistantData); err != nil || assistantData.Text != "可见的完整回复" {
		t.Fatalf("普通 assistant 回复被裁剪: %+v %v", assistantData, err)
	}
	tool := findAgentItem(t, all, "tool_call")
	assertToolProjection(t, tool.Data, false)
	command := findAgentItem(t, all, "command")
	assertCommandProjection(t, command.Data, false)
	fileChange := findAgentItem(t, all, "file_change")
	assertFileChangeProjection(t, fileChange.Data, false)

	verboseValue, err := m.itemList(ctx, ItemListInput{Thread: thread, Verbose: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	verbose := verboseValue.(ItemListOutput)
	if len(verbose.Items) != len(visible) {
		t.Fatalf("verbose 不应返回 reasoning: %+v", verbose.Items)
	}
	assertToolProjection(t, findAgentItem(t, verbose.Items, "tool_call").Data, true)
	assertCommandProjection(t, findAgentItem(t, verbose.Items, "command").Data, true)
	assertFileChangeProjection(t, findAgentItem(t, verbose.Items, "file_change").Data, true)

	defaultPage, err := m.itemList(ctx, ItemListInput{Thread: thread}, nil)
	if err != nil || len(defaultPage.(ItemListOutput).Items) != len(visible) {
		t.Fatalf("默认 limit=50 不正确: %v %v", defaultPage, err)
	}
	for _, limit := range []int{-1, 201} {
		if _, err = m.itemList(ctx, ItemListInput{Thread: thread, Limit: limit}, nil); reason(err) != "item_limit_invalid" {
			t.Errorf("非法 limit=%d 未拒绝: %v", limit, err)
		}
	}
}

func TestItemListEnforcesThreadAndAgentSource(t *testing.T) {
	ctx := context.Background()
	fake, err := runtimefake.New(runtimefake.Script{Scenarios: []runtimefake.Scenario{{Kind: "normal"}}})
	if err != nil {
		t.Fatal(err)
	}
	db, h, m, thread := fixture(t, fake)
	seedListItems(t, db, thread)
	other := insertListThread(t, db)
	otherItems := seedListItems(t, db, other)
	creator, sibling := addControlThreads(t, db)
	if _, err = db.Exec(`UPDATE p_agent_thread SET creator_ref=? WHERE id=?`, creator, thread); err != nil {
		t.Fatal(err)
	}

	// 普通用户沿用 Workspace 权限，但游标只能引用当前线程中的 item。
	h.caller = nil
	if _, err = m.itemList(ctx, ItemListInput{Thread: thread, Limit: 2, Cursor: otherItems[0].ID}, nil); reason(err) != "item_cursor_invalid" {
		t.Fatalf("跨线程游标未明确拒绝: %v", err)
	}
	if _, err = m.itemList(ctx, ItemListInput{Thread: thread, Cursor: "itm_missing"}, nil); reason(err) != "item_cursor_invalid" {
		t.Fatalf("未知游标未明确拒绝: %v", err)
	}

	h.caller = &host.CallerInfo{Principal: "prn_fixture", Client: "cli_sibling", AgentThread: sibling}
	if _, err = m.itemList(ctx, ItemListInput{Thread: thread}, nil); reason(err) != "thread_item_access_denied" {
		t.Fatalf("同 Workspace 兄弟 Agent 读取了线程: %v", err)
	}
	h.caller = &host.CallerInfo{Principal: "prn_fixture", Client: "cli_parent", AgentThread: creator}
	if _, err = m.itemList(ctx, ItemListInput{Thread: thread}, nil); err != nil {
		t.Fatalf("可信创建者不能读取直接子线程: %v", err)
	}
	h.caller = &host.CallerInfo{Principal: "prn_fixture", Client: "cli_self", AgentThread: thread}
	if _, err = m.itemList(ctx, ItemListInput{Thread: thread}, nil); err != nil {
		t.Fatalf("Agent不能读取自身线程: %v", err)
	}
}

func TestItemListReadsCompletedHistoryWithoutRuntimeCalls(t *testing.T) {
	ctx := context.Background()
	fake, err := runtimefake.New(runtimefake.Script{Scenarios: []runtimefake.Scenario{{Kind: "normal"}}})
	if err != nil {
		t.Fatal(err)
	}
	db, h, m, thread := fixture(t, fake)
	seedListItems(t, db, thread)
	creator, _ := addControlThreads(t, db)
	if _, err = db.Exec(`UPDATE p_agent_thread SET creator_ref=?,state='ended',completed_at=?,ended_at=? WHERE id=?`, creator, now(), now(), thread); err != nil {
		t.Fatal(err)
	}
	spy := &itemReadRuntime{Runtime: fake}
	h.runtime = spy
	h.caller = &host.CallerInfo{Principal: "prn_fixture", Client: "cli_parent", AgentThread: creator}
	value, err := m.itemList(ctx, ItemListInput{Thread: thread}, nil)
	if err != nil || len(value.(ItemListOutput).Items) == 0 {
		t.Fatalf("complete 后历史不可读: %+v %v", value, err)
	}
	if spy.calls != 0 {
		t.Fatalf("只读历史操作触发了运行时执行: %d 次", spy.calls)
	}
}

func seedListItems(t *testing.T, db *sql.DB, thread string) []AgentItem {
	t.Helper()
	ids := make([]string, 8)
	for i := range ids {
		ids[i] = newID("itm_")
	}
	sort.Strings(ids)
	kinds := []string{"assistant_message", "reasoning", "user_message", "tool_call", "reasoning", "command", "file_change", "assistant_message"}
	turns := []struct {
		id      string
		ordinal int
	}{{newID("trn_"), 3}, {newID("trn_"), 8}}
	for i, turn := range turns {
		if _, err := db.Exec(`INSERT INTO p_agent_turn(id,thread,ordinal,input_ref,state) VALUES(?,?,?,?,'completed')`, turn.id, thread, turn.ordinal, ids[i*4]); err != nil {
			t.Fatal(err)
		}
	}
	items := make([]AgentItem, len(ids))
	for i, id := range ids {
		turnIndex := i / 4
		turnOrdinal := i % 4
		kind := kinds[i]
		data := itemFixtureData(t, id, kind)
		created := int64(10000 - i)
		if _, err := db.Exec(`INSERT INTO p_agent_item(id,turn,ordinal,kind,status,data,created_at) VALUES(?,?,?,?,?,?,?)`, id, turns[turnIndex].id, turnOrdinal, kind, "done", string(data), created); err != nil {
			t.Fatal(err)
		}
		status := "done"
		items[i] = AgentItem{ID: id, Turn: turns[turnIndex].id, TurnOrdinal: turns[turnIndex].ordinal, Ordinal: turnOrdinal, Kind: kind, Status: &status, CreatedAt: created, Data: data}
	}
	return items
}

func itemFixtureData(t *testing.T, id, kind string) json.RawMessage {
	t.Helper()
	switch kind {
	case "user_message":
		data, err := json.Marshal(runtime.Message{Role: "user", Text: "原始用户消息"})
		if err != nil {
			t.Fatal(err)
		}
		return data
	case "tool_call":
		inner := json.RawMessage(`{"id":"tool-native","type":"dynamic_tool","providerTurnId":"provider-turn","status":"completed","toolName":"read","input":{"path":"fixture.txt","query":"Keep the literal word output in actual call arguments"},"output":{"content":[{"type":"text","text":"工具输出不能默认显示"}],"structuredContent":{"secret":"private-result"}}}`)
		data, err := json.Marshal(runtime.Item{ID: "native-" + id, Kind: kind, Data: inner})
		if err != nil {
			t.Fatal(err)
		}
		return data
	case "command":
		inner := json.RawMessage(`{"id":"command-native","type":"command_execution","providerTurnId":"provider-turn","status":"completed","command":"go test ./...","cwd":"/workspace","stdout":"标准输出秘密","stderr":"标准错误秘密","exitCode":0}`)
		data, err := json.Marshal(runtime.Item{ID: "native-" + id, Kind: kind, Text: "命令输出不能默认显示", Data: inner})
		if err != nil {
			t.Fatal(err)
		}
		return data
	case "file_change":
		inner := json.RawMessage(`{"id":"file-native","type":"file_change","providerTurnId":"provider-turn","status":"completed","title":"write","fileName":"fixture.txt","diffStr":"diff 结果正文","newStr":"原始写入参数"}`)
		data, err := json.Marshal(runtime.Item{ID: "native-" + id, Kind: kind, Data: inner})
		if err != nil {
			t.Fatal(err)
		}
		return data
	default:
		text := "可见的完整回复"
		if kind == "reasoning" {
			text = "reasoning 不应输出"
		}
		data, err := json.Marshal(runtime.Item{ID: "native-" + id, Kind: kind, Text: text})
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
}

func findAgentItem(t *testing.T, items []AgentItem, kind string) AgentItem {
	t.Helper()
	for _, item := range items {
		if item.Kind == kind {
			return item
		}
	}
	t.Fatalf("找不到 kind=%s 的 item: %+v", kind, items)
	return AgentItem{}
}

func assertToolProjection(t *testing.T, raw json.RawMessage, verbose bool) {
	t.Helper()
	var item runtime.Item
	if err := json.Unmarshal(raw, &item); err != nil {
		t.Fatal(err)
	}
	var details map[string]json.RawMessage
	if err := json.Unmarshal(item.Data, &details); err != nil {
		t.Fatal(err)
	}
	if _, ok := details["toolName"]; !ok {
		t.Fatalf("工具调用缺少工具名称: %s", item.Data)
	}
	if _, ok := details["input"]; !ok {
		t.Fatalf("工具调用缺少参数: %s", item.Data)
	}
	var input map[string]json.RawMessage
	if err := json.Unmarshal(details["input"], &input); err != nil {
		t.Fatal(err)
	}
	var query string
	if err := json.Unmarshal(input["query"], &query); err != nil || query != "Keep the literal word output in actual call arguments" {
		t.Fatalf("调用参数文本被关键词改写: %q %v", query, err)
	}
	_, hasOutput := details["output"]
	if hasOutput != verbose {
		t.Fatalf("verbose=%v 时工具结果保留状态错误: %s", verbose, item.Data)
	}
}

func assertCommandProjection(t *testing.T, raw json.RawMessage, verbose bool) {
	t.Helper()
	var item runtime.Item
	if err := json.Unmarshal(raw, &item); err != nil {
		t.Fatal(err)
	}
	var details map[string]json.RawMessage
	if err := json.Unmarshal(item.Data, &details); err != nil {
		t.Fatal(err)
	}
	if _, ok := details["command"]; !ok {
		t.Fatalf("命令项缺少命令输入: %s", item.Data)
	}
	for _, key := range []string{"stdout", "stderr"} {
		_, exists := details[key]
		if exists != verbose {
			t.Fatalf("verbose=%v 时 %s 可见状态错误: %s", verbose, key, item.Data)
		}
	}
	_, hasExitCode := details["exitCode"]
	if hasExitCode != verbose {
		t.Fatalf("verbose=%v 时 exitCode 可见状态错误: %s", verbose, item.Data)
	}
	if !verbose && item.Text != "" {
		t.Fatalf("命令输出通过 Item.Text 泄漏: %q", item.Text)
	}
}

func assertFileChangeProjection(t *testing.T, raw json.RawMessage, verbose bool) {
	t.Helper()
	var item runtime.Item
	if err := json.Unmarshal(raw, &item); err != nil {
		t.Fatal(err)
	}
	var details map[string]json.RawMessage
	if err := json.Unmarshal(item.Data, &details); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{"title": "write", "fileName": "fixture.txt", "newStr": "原始写入参数"} {
		var got string
		if err := json.Unmarshal(details[key], &got); err != nil || got != want {
			t.Fatalf("文件变更输入字段 %s 未保留: got=%q want=%q err=%v", key, got, want, err)
		}
	}
	_, hasDiff := details["diffStr"]
	if hasDiff != verbose {
		t.Fatalf("verbose=%v 时 diffStr 可见状态错误: %s", verbose, item.Data)
	}
}

func insertListThread(t *testing.T, db *sql.DB) string {
	t.Helper()
	id := newID("thr_")
	if _, err := db.Exec(`INSERT INTO p_agent_thread(id,identity,instance,node,workspace,state,started_at) VALUES(?,'agt_fixture','rti_fixture','node_fixture','ws_fixture','ended',?)`, id, now()); err != nil {
		t.Fatal(err)
	}
	return id
}

type itemReadRuntime struct {
	runtime.Runtime
	calls int
}

func (r *itemReadRuntime) StartTurn(ctx context.Context, ref runtime.ThreadRef, in runtime.TurnInput) (runtime.TurnRef, error) {
	r.calls++
	return r.Runtime.StartTurn(ctx, ref, in)
}

func (r *itemReadRuntime) ResumeThread(ctx context.Context, ref runtime.ThreadRef) (runtime.ThreadRef, error) {
	r.calls++
	return r.Runtime.ResumeThread(ctx, ref)
}

func (r *itemReadRuntime) Inspect(ctx context.Context, ref runtime.ThreadRef) (runtime.Observed, error) {
	r.calls++
	return r.Runtime.Inspect(ctx, ref)
}
