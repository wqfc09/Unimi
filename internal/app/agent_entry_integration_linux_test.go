//go:build linux && sandboxintegration

package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/op"
	sandboxrole "github.com/wqfc09/unimi/core/contract/roles/sandbox"
	agentenv "github.com/wqfc09/unimi/plugins/runtime-agent-env"
	"github.com/wqfc09/unimi/plugins/sandbox"
)

// TestAgentEntryLifecycle 使用本机协议上游，真实运行 Core、MCP、restic、T3 与 Pi。
// 上游响应是测试数据，不能将此用例称为真实模型验收。
func TestAgentEntryLifecycle(t *testing.T) {
	route := agentenv.DefaultRoute()
	for _, name := range []string{"UNIMI_AGENT_PACKAGE_ROOT", "UNIMI_SUPERVISOR_PATH", "UNIMI_BWRAP_PATH", "UNIMI_CGROUP_PARENT", "UNIMI_RESTIC_BINARY"} {
		if !filepath.IsAbs(os.Getenv(name)) {
			t.Fatalf("%s must be an absolute path owned by this test run", name)
		}
	}
	root, err := os.MkdirTemp("", "ae-")
	if err != nil {
		t.Fatal(err)
	}
	home, project := filepath.Join(root, "home"), filepath.Join(root, "project")
	for _, path := range []string{home, project} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(project, "source.txt"), []byte("entry source fixture\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	var handle sandboxrole.Handle
	completed := false
	t.Cleanup(func() {
		if !completed {
			if handle.ID != "" {
				cleanup, stop := context.WithTimeout(context.Background(), 8*time.Second)
				defer stop()
				if err := sandbox.StopLinuxSupervisor(cleanup, handle, 2*time.Second); err == nil {
					_ = sandbox.CloseLinuxSupervisor(cleanup, handle)
				}
			}
			t.Log("retained entry diagnostics:", root)
			return
		}
		if err := os.RemoveAll(root); err != nil {
			t.Error(err)
		}
	})
	var responses atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fake-entry-upstream-key" {
			t.Error("upstream did not receive its fixture credential")
		}
		if r.Method == http.MethodGet && r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"object":"list","data":[{"id":%q,"object":"model"}]}`, route)
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/v1/responses" {
			t.Error("unexpected fixture endpoint:", r.Method, r.URL.Path)
			http.Error(w, "unknown fixture endpoint", http.StatusNotFound)
			return
		}
		var request struct {
			Model     string                  `json:"model"`
			Stream    bool                    `json:"stream"`
			Reasoning struct{ Effort string } `json:"reasoning"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Model != route || !request.Stream || request.Reasoning.Effort != "high" {
			t.Error("Pi did not send the fixed Responses streaming request with High reasoning")
			http.Error(w, "invalid fixture request", http.StatusBadRequest)
			return
		}
		responses.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		emit := func(kind string, payload map[string]any) {
			payload["type"] = kind
			data, err := json.Marshal(payload)
			if err != nil {
				t.Error(err)
				return
			}
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, data)
		}
		reasoning := map[string]any{"id": "rs_fixture", "type": "reasoning", "summary": []any{map[string]any{"type": "summary_text", "text": "INTERNAL_THINKING_ONLY"}}}
		message := map[string]any{"id": "msg_fixture", "type": "message", "role": "assistant", "status": "completed", "phase": "final_answer", "content": []any{map[string]any{"type": "output_text", "text": "ENTRY_PROTOCOL_OK", "annotations": []any{}}}}
		emit("response.created", map[string]any{"response": map[string]any{"id": "resp_fixture", "status": "in_progress"}})
		emit("response.output_item.added", map[string]any{"output_index": 0, "item": reasoning})
		emit("response.reasoning_summary_text.delta", map[string]any{"output_index": 0, "delta": "INTERNAL_THINKING_ONLY"})
		emit("response.output_item.done", map[string]any{"output_index": 0, "item": reasoning})
		emit("response.output_item.added", map[string]any{"output_index": 1, "item": message})
		emit("response.output_text.delta", map[string]any{"output_index": 1, "content_index": 0, "delta": "ENTRY_PROTOCOL_OK"})
		emit("response.output_item.done", map[string]any{"output_index": 1, "item": message})
		emit("response.completed", map[string]any{"response": map[string]any{"id": "resp_fixture", "object": "response", "model": route, "status": "completed", "output": []any{reasoning, message}, "usage": map[string]any{"input_tokens": 8, "output_tokens": 4, "total_tokens": 12}}})
		w.(http.Flusher).Flush()
	}))
	defer upstream.Close()
	configuration := fmt.Sprintf(`[node]
id="node_agent_entry"
profile="minimal"
listen="unix"
[plugins]
enabled=["files","restic","keynode","magpie","collab","sandbox","agent-env","agent"]
[roles]
"secret.backend"="keynode"
"snapshot.store"="restic"
"model.endpoint"="magpie"
"sandbox.backend"="sandbox"
"agent.env"="agent-env"
[plugin.keynode]
directory=%q
[plugin.restic]
binary=%q
location="local"
access="direct"
[plugin.restic.repositories.ws_entry]
path=%q
password_ref="secret://restic/entry"
[plugin.magpie]
upstream_url=%q
secret_ref="secret://magpie/entry"
upstream_auth="bearer"
listen_address="127.0.0.1:0"
[[plugin.magpie.routes]]
id=%q
label="Local protocol fixture"
protos=["openai.responses"]
[plugin.sandbox]
helper_path=%q
bubblewrap_path=%q
cgroup_parent=%q
memory_bytes=1073741824
processes=256
[plugin.agent-env]
package_root=%q
version="entry-protocol-fixture"
default_route=%q
`, filepath.Join(root, "vault"), os.Getenv("UNIMI_RESTIC_BINARY"), filepath.Join(root, "repository"), upstream.URL, route, os.Getenv("UNIMI_SUPERVISOR_PATH"), os.Getenv("UNIMI_BWRAP_PATH"), os.Getenv("UNIMI_CGROUP_PARENT"), os.Getenv("UNIMI_AGENT_PACKAGE_ROOT"), route)
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(configuration), 0600); err != nil {
		t.Fatal(err)
	}
	if err := KeynodeInitialize(ctx, home, func(KeynodeInitialization) error { return nil }); err != nil {
		t.Fatal(err)
	}
	serviceContext, stopService := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		done <- ServeWithOptions(serviceContext, home, "node_agent_entry", project, false, ServeOptions{MCPListen: "127.0.0.1:0"})
	}()
	t.Cleanup(func() {
		stopService()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(12 * time.Second):
			t.Error("entry daemon did not stop")
		}
	})
	deadline := time.Now().Add(45 * time.Second)
	for {
		if result, err := Call(ctx, home, nodeEntryRequest("hub.overview", map[string]any{})); err == nil && result.Err == nil {
			break
		}
		select {
		case err := <-done:
			done <- err
			t.Fatal("entry daemon startup failed:", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("entry daemon startup exceeded 45 seconds")
		}
		time.Sleep(50 * time.Millisecond)
	}
	callSequence := 0
	call := func(name string, args any) op.Result {
		t.Helper()
		request := nodeEntryRequest(name, args)
		callSequence++
		request.IdempotencyKey = fmt.Sprintf("entry-%s-%d", name, callSequence)
		result, err := Call(ctx, home, request)
		if err != nil || result.Err != nil {
			t.Fatal(name, err, result.Err)
		}
		return result
	}
	for ref, value := range map[string]string{"secret://restic/entry": "fake-entry-restic-secret", "secret://magpie/entry": "fake-entry-upstream-key"} {
		if _, err := ManageSecrets(ctx, home, "set", SecretAdminRequest{Ref: ref, Value: []byte(value)}); err != nil {
			t.Fatal(err)
		}
	}
	wait := func(work string) map[string]any {
		t.Helper()
		result := call("work.wait", map[string]any{"work": work, "timeout": 60}).Data.(map[string]any)
		if result["state"] != "succeeded" {
			t.Fatalf("entry work %s did not succeed: state=%s", work, result["state"])
		}
		return result
	}
	call("workspace.register", map[string]any{"workspace": "ws_entry", "label": "entry fixture", "kind": "plain", "node": "node_agent_entry", "path": ".", "path_name": "project"})
	created := call("snapshot.create", map[string]any{"workspace": "ws_entry"})
	wait(created.Data.(map[string]any)["work"].(string))
	snapshot := call("snapshot.list", map[string]any{"workspace": "ws_entry"}).Data.([]any)[0].(map[string]any)["snapshot"].(string)
	session := call("session.start", map[string]any{"workspace": "ws_entry"}).Data.(map[string]any)["session"].(map[string]any)["id"].(string)
	identity := call("agent.identity.register", map[string]any{"label": "entry fixture", "instance": "rti_pi", "workspace": "ws_entry", "mode": "approval-required", "model": "default"}).Data.(map[string]any)["identity"].(string)
	started := call("agent.thread.start", map[string]any{"identity": identity, "snapshot": snapshot, "session": session, "task": "Reply with ENTRY_PROTOCOL_OK only. Do not use tools or modify files."})
	startWork := started.Data.(map[string]any)["work"].(string)
	db := nodeEntryDB(t, home)
	var thread, checkout string
	deadline = time.Now().Add(60 * time.Second)
	for {
		var startState, startResult string
		if err := db.QueryRow(`SELECT state,coalesce(result,'') FROM work WHERE id=?`, startWork).Scan(&startState, &startResult); err == nil && (startState == "failed" || startState == "unknown" || startState == "cancelled") {
			t.Fatalf("Agent start stopped before turn completion: %s %s", startState, startResult)
		}
		if handle.ID == "" {
			var receiptJSON string
			if err := db.QueryRow(`SELECT result FROM work_attempt WHERE work=? AND kind='agent.sandbox.create' AND state='succeeded'`, startWork).Scan(&receiptJSON); err == nil {
				var receipt struct{ Data sandboxrole.Handle }
				if err := json.Unmarshal([]byte(receiptJSON), &receipt); err != nil {
					t.Fatal(err)
				}
				handle = receipt.Data
			}
		}
		if err := db.QueryRow(`SELECT id,checkout FROM p_agent_thread WHERE work=?`, startWork).Scan(&thread, &checkout); err == nil {
			got := call("agent.thread.get", map[string]any{"thread": thread}).Data.(map[string]any)
			turns := got["turns"].([]any)
			if len(turns) > 0 && turns[0].(map[string]any)["state"] == "completed" {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("real T3/Pi response did not reach terminal")
		}
		time.Sleep(100 * time.Millisecond)
	}
	status := call("work.status", map[string]any{"work": startWork}).Data.(map[string]any)
	if status["state"] != "running" || responses.Load() == 0 {
		t.Fatal("response terminal ended the Start Work or bypassed the protocol fixture")
	}
	data, err := json.Marshal(status)
	if err != nil {
		t.Fatal(err)
	}
	var original host.WorkRecord
	if err := json.Unmarshal(data, &original); err != nil {
		t.Fatal(err)
	}
	for _, attempt := range original.Attempts {
		if attempt.Kind == "agent.sandbox.create" && attempt.State == "succeeded" {
			var receipt struct{ Data sandboxrole.Handle }
			if err := json.Unmarshal(attempt.Result, &receipt); err != nil {
				t.Fatal(err)
			}
			handle = receipt.Data
		}
	}
	items := call("agent.item.list", map[string]any{"thread": thread}).Data.(map[string]any)["items"].([]any)
	for _, rawItem := range items {
		item := rawItem.(map[string]any)
		if item["kind"] == "reasoning" {
			t.Fatal("default item listing included reasoning")
		}
	}
	data, err = json.Marshal(items)
	if err != nil || !strings.Contains(string(data), "ENTRY_PROTOCOL_OK") || strings.Contains(string(data), "INTERNAL_THINKING_ONLY") {
		t.Fatal("normal item listing did not preserve the reply while hiding reasoning")
	}
	verified := call("snapshot.verify", map[string]any{"workspace": "ws_entry", "snapshot": snapshot, "location": "local"}).Data.(map[string]any)["work"].(string)
	wait(verified)
	plan := call("plan.update", map[string]any{"workspace": "ws_entry", "session": thread, "goal": "Verify the entry fixture", "state": "done", "expected_version": 0, "steps": []any{map[string]any{"ordinal": 1, "title": "Real restic snapshot verified", "state": "done", "evidence": verified}}}).Data.(map[string]any)["plan"].(map[string]any)["id"].(string)
	completeWork := call("agent.thread.complete", map[string]any{"thread": thread, "plan": plan, "handoff": "The local Responses protocol fixture completed; source and session are retained."}).Data.(map[string]any)["work"].(string)
	wait(completeWork)
	wait(startWork)
	var stoppedAndClosed int
	if err := db.QueryRow(`SELECT count(*) FROM work_attempt WHERE work=? AND kind IN ('agent.sandbox.stop','agent.sandbox.close') AND state='succeeded'`, completeWork).Scan(&stoppedAndClosed); err != nil || stoppedAndClosed != 2 {
		t.Fatal("completion did not persist whole-tree stop and close receipts:", err)
	}
	if got := call("agent.thread.get", map[string]any{"thread": thread}).Data.(map[string]any); got["state"] != "ended" {
		t.Fatal("thread was not normally completed")
	}
	var issued, revoked int
	if err := db.QueryRow(`SELECT count(*),coalesce(sum(c.revoked_at IS NOT NULL AND t.revoked_at IS NOT NULL),0) FROM authz_client c JOIN authz_token t ON t.client=c.id WHERE c.agent_thread=?`, thread).Scan(&issued, &revoked); err != nil || issued < 1 || revoked != issued {
		t.Fatalf("actor credentials were not all revoked: issued=%d revoked=%d err=%v", issued, revoked, err)
	}
	var copyPath string
	if err := db.QueryRow(`SELECT path FROM p_filesystem_checkout WHERE id=? AND method='restic_restore' AND released_at IS NOT NULL`, checkout).Scan(&copyPath); err != nil {
		t.Fatal("released private checkout receipt missing:", err)
	}
	if content, err := os.ReadFile(filepath.Join(copyPath, "source.txt")); err != nil || string(content) != "entry source fixture\n" {
		t.Fatal("private checkout was not retained")
	}
	var sessionFiles int
	if err := filepath.WalkDir(filepath.Join(home, "agent-homes", "node_agent_entry", identity, thread), func(path string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && strings.HasSuffix(path, ".jsonl") {
			sessionFiles++
		}
		return err
	}); err != nil || sessionFiles == 0 {
		t.Fatal("SDK session files were not retained:", err)
	}
	if handle.ID == "" {
		t.Fatal("original Start Work did not preserve the supervisor Handle")
	}
	for _, path := range []string{filepath.Join(os.Getenv("UNIMI_CGROUP_PARENT"), "unimi-"+handle.ID), handle.Socket} {
		deadline = time.Now().Add(3 * time.Second)
		for {
			if _, err := os.Stat(path); os.IsNotExist(err) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("empty supervisor was not closed:", path)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	completed = true
	t.Log("formal entry + real Core/MCP/restic/T3/Pi passed with a local fake Responses upstream; Start Work awaited complete, actor keys revoked, supervisor closed, checkout and SDK session retained")
}
