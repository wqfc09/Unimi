package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/internal/unimissh"
)

type cloudDesktopTest struct {
	program string
	edge    *httptest.Server
	address string
}

type cloudFixture struct {
	*nodeEntryFixture
	peerAddress string
	restart     func() *mcp.ClientSession
	restartPeer func()
	restartSSH  func()
	admin       func(string, any) op.Result
}

func startCloudFixture(t *testing.T, browserModule string, desktop ...cloudDesktopTest) (*cloudFixture, *mcp.ClientSession, func(bool), *mcp.ClientSession) {
	t.Helper()
	addr := pairingAddress(t)
	f := setupNodeEntry(t, "wss://"+addr+"/node", addr)
	opts := authz.TokenIssueOptions{
		Label: "cloud-test", RunProfile: "default", ExpiresAt: time.Now().Add(time.Hour),
		Scopes: []authz.TokenScope{{Node: "node_entry_a", Risk: []op.Risk{op.RiskRead, op.RiskWrite, op.RiskExec}}},
	}
	key, err := IssueClientKey(t.Context(), f.a, opts)
	if err != nil {
		t.Fatal(err)
	}
	opts.Label = "second-cloud"
	other, err := IssueClientKey(t.Context(), f.a, opts)
	if err != nil {
		t.Fatal(err)
	}
	f.stopA()
	config := fmt.Sprintf(`[node]
id="node_entry_a"
profile="minimal"
listen="unix"
[plugins]
enabled=["files","cloud-env"]
[[plugin.cloud-env.bindings]]
id="sample"
client="%s"
node="node_entry_b"
workspace="ws_remote"
`, key.Client.ID)
	var sshTo []string
	var restartPeer, restartSSH func()
	if browserModule != "" {
		node, err := exec.LookPath("node")
		if err != nil {
			t.Fatal(err)
		}
		root := filepath.Dir(f.a)
		writeTerminalKeys(t, root)
		config += fmt.Sprintf(`ssh_user="owner"
identity_file=%q
host_public_key_file=%q
playwright_node=%q
playwright_module=%q
`, root+"/owner", root+"/host.pub", node, browserModule)
		sshTo = []string{"node_entry_b"}
		f.stopB()
		restartPeer = func() {
			f.stopB = nodeEntryService(t, f.b, "node_entry_b", f.workspace, ServeOptions{PeerListen: addr, SSHFrom: []string{"node_entry_a"}})
		}
		restartPeer()
		cfg := unimissh.ServerConfig{Root: f.workspace, HostKeyFile: root + "/host", User: "owner", AuthorizedKeyFile: root + "/owner.pub", Exec: true, SFTPRead: true}
		if len(desktop) > 0 {
			cfg.CUAProgram = desktop[0].program
			config += "cua=true\n"
			if desktop[0].edge != nil {
				config += fmt.Sprintf(`adapter="gemini-app"
allow_links=true
[listen]
peer=""
client=%q
public_url=%q
`, desktop[0].address, desktop[0].edge.URL)
			}

		}
		var stopSSH func()
		restartSSH = func() {
			if stopSSH != nil {
				stopSSH()
			}
			ln, err := net.Listen("unix", filepath.Join(f.b, "run", "unimissh.sock"))
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() { done <- cfg.Serve(ctx, ln) }()
			stopSSH = func() {
				cancel()
				if err := <-done; err != nil {
					t.Error(err)
				}
			}
		}
		restartSSH()
		t.Cleanup(func() { stopSSH() })
	}
	config += fmt.Sprintf(`[[plugin.cloud-env.bindings]]
id="sibling"
client="%s"
node="node_entry_b"
workspace="ws_remote"
[[plugin.cloud-env.bindings]]
id="foreign"
adapter="openai"
client="%s"
node="node_entry_b"
workspace="ws_remote"
`, key.Client.ID, other.Client.ID)
	if err := os.WriteFile(filepath.Join(f.a, "config.toml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	face := &clientFaceFixture{home: f.a, address: pairingAddress(t)}
	var edge *httptest.Server
	if len(desktop) > 0 && desktop[0].edge != nil {
		face.address = desktop[0].address
		edge = desktop[0].edge
	}

	start := func() {
		f.stopA = nodeEntryService(t, f.a, "node_entry_a", filepath.Join(filepath.Dir(f.a), "a-workspace"), ServeOptions{ClientListen: face.address, SSHTo: sshTo, PeerRoutes: map[string]string{"node_entry_b": "wss://" + addr + "/node"}})
	}
	start()
	f.allow(t, "read", "write")
	nodeEntryLocal(t, f.a, nodeEntryRequest("env.status", struct{}{}))
	nodeEntryLocal(t, f.b, nodeEntryRequest("local.status", struct{}{}))
	session := (&mcpFixture{address: face.address}).connect(t, key.Key, "2026-07-28")
	list, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	expected := map[string]bool{"env_context": true, "files_ls": true, "files_read": true, "files_write": true, "files_edit": true, "files_git": true}
	for _, name := range []string{"env_search", "env_describe", "env_skill", "env_invoke", "work_batchrun", "work_status", "work_wait", "work_list", "work_cancel", "work_attach", "work_resume"} {
		expected[name] = true
	}
	if browserModule != "" {
		for _, name := range []string{"ssh_exec", "ssh_sftp", "browser_playwright", "work_run"} {
			expected[name] = true
		}
	}
	if len(desktop) > 0 {
		for _, name := range []string{"desktop_cua_get_api_reference", "desktop_cua_run_code", "desktop_cua_reset"} {
			expected[name] = true
		}
	}
	for _, tool := range list.Tools {
		if tool.Name == "work_batchrun" {
			raw, err := json.Marshal(tool.InputSchema)
			var schema struct{ Required []string }
			if err != nil || json.Unmarshal(raw, &schema) != nil || fmt.Sprint(schema.Required) != "[id steps idempotency_key]" {
				t.Fatalf("missing required arguments %s", raw)
			}
		}
		if !expected[tool.Name] {
			t.Fatal("unexpected cloud tool", tool.Name)
		}
		delete(expected, tool.Name)
	}
	if len(expected) > 0 {
		t.Fatal("missing cloud tools", expected)
	}
	file := map[string]any{"id": "sample", "path": "data.txt"}
	if r := mcpCall(t, session, "files_read", file); r.Err == nil {
		t.Fatal("started enabled")
	}
	toggle := nodeEntryRequest("env.set", map[string]any{"id": "sample", "enabled": true})
	raw, _ := json.Marshal(toggle)
	if _, res, _ := face.do(t, http.MethodPost, "/api/invoke", raw, nil, map[string]string{"Authorization": "Bearer " + key.Key}); res.Err == nil {
		t.Fatal("bearer changed own binding")
	}
	var cookie *http.Cookie
	if edge == nil {
		cookie = face.login(t)
	} else {
		client := edge.Client()
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		cookie = loginThroughClient(t, face.home, edge.URL, client)
		if !strings.Contains(session.InitializeResult().Instructions, "env_search") {
			t.Fatal("missing Gemini instructions")
		}
	}
	statusBody, _ := json.Marshal(nodeEntryRequest("local.status", struct{}{}))
	if _, res, _ := face.do(t, http.MethodPost, "/api/invoke", statusBody, cookie, nil); res.Err == nil {
		t.Fatal("browser exposed private node detection")
	}
	toggleBinding := func(id string, enabled bool) {
		t.Helper()
		raw, err := json.Marshal(nodeEntryRequest("env.set", map[string]any{"id": id, "enabled": enabled}))
		if err != nil {
			t.Fatal(err)
		}
		if status, res, _ := face.do(t, http.MethodPost, "/api/invoke", raw, cookie, nil); status != http.StatusOK || res.Err != nil {
			t.Fatal("owner control", status, res.Err)
		}
	}
	for _, id := range []string{"sample", "sibling", "foreign"} {
		toggleBinding(id, true)
	}
	otherSession := (&mcpFixture{address: face.address}).connect(t, other.Key, "2026-07-28")
	restart := func() *mcp.ClientSession {
		start()
		cookie = face.login(t)
		return (&mcpFixture{address: face.address}).connect(t, key.Key, "2026-07-28")
	}
	admin := func(name string, args any) op.Result {
		t.Helper()
		raw, err := json.Marshal(nodeEntryRequest(name, args))
		if err != nil {
			t.Fatal(err)
		}
		_, res, _ := face.do(t, http.MethodPost, "/api/invoke", raw, cookie, nil)
		return res
	}
	return &cloudFixture{f, addr, restart, restartPeer, restartSSH, admin}, session, func(enabled bool) { toggleBinding("sample", enabled) }, otherSession
}

func TestCloudMCPBoundWorkspace(t *testing.T) {
	f, session, _, _ := startCloudFixture(t, "")
	file := map[string]any{"id": "sample", "path": "data.txt"}
	data := strings.Repeat("irrelevant line\n", 80000) + "needle: 42\n"
	if err := os.WriteFile(filepath.Join(f.workspace, "large.txt"), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	page := requireMCPResult(t, mcpCall(t, session, "files_read", map[string]any{"id": "sample", "path": "large.txt", "query": "needle", "limit": 1})).Data.(map[string]any)
	if page["content"] != "80001: needle: 42" {
		t.Fatal("missing source-side result")
	}
	t.Logf("files_read %d bytes -> %q", len(data), page["content"])
	baseline := requireMCPResult(t, mcpCall(t, session, "files_read", file)).Data.(map[string]any)
	edit := map[string]any{"id": "sample", "path": "data.txt", "old": "seed", "new": "sprout", "revision": baseline["revision"]}
	requireMCPResult(t, mcpCall(t, session, "files_edit", edit))
	if r := mcpCall(t, session, "files_edit", edit); r.Err == nil || r.Err.Reason != "revision_mismatch" {
		t.Fatal("stale edit", r.Err)
	}
	if got, err := os.ReadFile(filepath.Join(f.workspace, "data.txt")); err != nil || string(got) != "sprout" {
		t.Fatal("unexpected contents", err)
	}
	f.allow(t)
	if r := mcpCall(t, session, "files_read", file); r.Err == nil {
		t.Fatal("revoked delegation still allowed")
	}
}

// 使用临时密钥、回环节点和合成测试页。运行时显式提供本机 Playwright 入口。
func TestCloudPlaywrightDemo(t *testing.T) {
	module := os.Getenv("UNIMI_TEST_PLAYWRIGHT_MODULE")
	if module == "" {
		t.Skip("set UNIMI_TEST_PLAYWRIGHT_MODULE to Playwright index.mjs")
	}
	f, session, _, _ := startCloudFixture(t, module)
	call := func(name string, args map[string]any) map[string]any {
		t.Helper()
		args["id"] = "sample"
		return requireMCPResult(t, mcpCall(t, session, name, args)).Data.(map[string]any)
	}
	shell := call("ssh_exec", map[string]any{"command": "printf 'verified' > sample.txt; printf 'ready'; exit 7"})
	if shell["stdout"] != "ready" || shell["exit_code"] != float64(7) {
		t.Fatal(shell)
	}
	if call("ssh_sftp", map[string]any{"path": "sample.txt"})["content"] != "verified" {
		t.Fatal("missing SSH output")
	}
	// 可选的合成桌面夹具在临时目录独立准备，SSH 只取最终回执。
	if fixture := os.Getenv("UNIMI_TEST_CUA_FIXTURE"); fixture != "" {
		command := "cd " + shellQuote(fixture) + " && exec ./node probe.mjs"
		receipt := call("ssh_exec", map[string]any{"command": command})
		stdout, _ := receipt["stdout"].(string)
		if receipt["exit_code"] != float64(0) || !strings.Contains(stdout, "APP_ACCESS_DENIED") || !strings.Contains(stdout, "Count: 0 -> 1") || !strings.Contains(stdout, "EOF OK") {
			t.Fatalf("CUA fixture failed: %v", receipt)
		}
		t.Logf("MCP -> SSH -> DSH fixture: %s", stdout)
	}
	page := `<meta charset="utf-8"><input><button onclick="document.querySelector('output').textContent=document.querySelectorAll('li').length+':'+document.querySelector('input').value">count</button><output></output>` + strings.Repeat("<li>本地记录</li>", 5000)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, page)
	}))
	defer server.Close()
	value := "测试' $(echo ignored)"
	args := map[string]any{"url": server.URL, "steps": []any{map[string]any{"action": "fill", "selector": "input", "value": value}, map[string]any{"action": "click", "selector": "button"}}, "selector": "output", "extract": "text"}
	got := call("browser_playwright", args)
	if got["text"] != "5000:"+value || got["completed"] != float64(2) {
		t.Fatalf("result %v", got)
	}
	t.Logf("MCP -> SSH -> Chrome %d bytes -> %v", len(page), got)
	count := call("browser_playwright", map[string]any{"url": server.URL, "selector": "li", "extract": "count"})
	if count["count"] != float64(5000) {
		t.Fatal(count)
	}
	large := strings.Repeat("中", 6000)
	if err := os.WriteFile(filepath.Join(f.workspace, "utf8.txt"), []byte(large), 0600); err != nil {
		t.Fatal(err)
	}
	first := call("ssh_sftp", map[string]any{"path": "utf8.txt"})
	second := call("ssh_sftp", map[string]any{"path": "utf8.txt", "offset": first["next_offset"]})
	if first["truncated"] != true || second["truncated"] != false || first["content"].(string)+second["content"].(string) != large {
		t.Fatal("SFTP page boundary")
	}
	f.allow(t)
	if r := mcpCall(t, session, "browser_playwright", args); r.Err == nil {
		t.Fatal("browser ran after revocation")
	}
}

// 只在明确提供本机助手、计数器回执和浏览器入口时操作专用测试应用。
func TestCloudCUACounter(t *testing.T) {
	module, program, receipt := os.Getenv("UNIMI_TEST_PLAYWRIGHT_MODULE"), os.Getenv("UNIMI_TEST_CUA_PROGRAM"), os.Getenv("UNIMI_TEST_COUNTER")
	if module == "" || program == "" || receipt == "" {
		t.Skip("requires Unimi Counter and DSH on Mac")
	}
	_, session, enable, _ := startCloudFixture(t, module, cloudDesktopTest{program: program})
	ref := func() string {
		reply := requireMCPResult(t, mcpCall(t, session, "desktop_cua_get_api_reference", map[string]any{"id": "sample"})).Data.(map[string]any)
		if !strings.Contains(reply["text"].(string), "getAccessibilityTree") {
			t.Fatal("missing reference")
		}
		return reply["session"].(string)
	}
	token := ref()
	if r := mcpCall(t, session, "desktop_cua_reset", map[string]any{"id": "sample", "session": "foreign"}); r.Err == nil {
		t.Fatal("accepted foreign token")
	}
	if r := mcpCall(t, session, "desktop_cua_get_api_reference", map[string]any{"id": "sample"}); r.Err == nil {
		t.Fatal("second desktop connection")
	}
	run := func(code string) *mcp.CallToolResult {
		t.Helper()
		reply, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "desktop_cua_run_code", Arguments: map[string]any{"id": "sample", "session": token, "code": code, "description": "Unimi Counter 单窗口验收"}})
		if err != nil {
			t.Fatal(err)
		}
		if reply.IsError || len(reply.Content) == 0 {
			t.Fatalf("DSH error %v", reply.StructuredContent)
		}
		return reply
	}
	readCount := func() int {
		t.Helper()
		data, err := os.ReadFile(receipt)
		var n int
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fmt.Sscan(string(data), &n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := readCount()
	tree := run(`var app=await cua.getApp("de.wqfc.unimi.counter");
var windows=(await app.getWindows()).filter(x=>x.title==="Unimi Counter" && x.isOnScreen);
if(windows.length!==1)throw Error("expected one visible Unimi Counter window");
var w=await app.getWindow(windows[0].windowId); var tree=await w.getAccessibilityTree(); inspect(tree)`)
	text := tree.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(text, "AgentENV · E2") || !strings.Contains(text, fmt.Sprintf("Count: %d", before)) {
		t.Fatal("unexpected window", text)
	}
	run(`var button=tree.match(/\[(\d+)\] AXButton "Increment"/); if(!button)throw Error("missing Increment"); inspect(await w.invoke(button[1]))`)
	if got := readCount(); got != before+1 {
		t.Fatalf("counter %d -> %d", before, got)
	}
	shot := run(`inspect(await w.getAccessibilityTree());inspect(await w.getScreenshot())`)
	if len(shot.Content) != 2 || !strings.Contains(shot.Content[0].(*mcp.TextContent).Text, fmt.Sprintf("Count: %d", before+1)) {
		t.Fatal("expected updated tree and image", shot.StructuredContent)
	}
	img := shot.Content[1].(*mcp.ImageContent)
	if len(img.Data) == 0 || len(shot.Content[0].(*mcp.TextContent).Text) > 8192 {
		t.Fatal("image projection")
	}
	t.Logf("MCP -> node -> SSH -> DSH: %d -> %d, %s %d bytes", before, before+1, img.MIMEType, len(img.Data))
	if name := os.Getenv("UNIMI_TEST_COUNTER_IMAGE"); name != "" {
		if err := os.WriteFile(name, img.Data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	reset := map[string]any{"id": "sample", "session": token}
	requireMCPResult(t, mcpCall(t, session, "desktop_cua_reset", reset))
	if r := mcpCall(t, session, "desktop_cua_reset", reset); r.Err == nil {
		t.Fatal("reset accepted twice")
	}
	token = ref()
	enable(false)
	enable(true)
	if r := mcpCall(t, session, "desktop_cua_reset", map[string]any{"id": "sample", "session": token}); r.Err == nil {
		t.Fatal("pause preserved desktop")
	}
}

func TestCloudDirectoryAndWork(t *testing.T) {
	f, session, enable, foreign := startCloudFixture(t, "")
	if !strings.Contains(foreign.InitializeResult().Instructions, "work_status") || session.InitializeResult().Instructions != "" {
		t.Fatal("unexpected cross-client OpenAI instructions")
	}
	remote := requireMCPResult(t, mcpCall(t, foreign, "env_context", map[string]any{}))
	bindings := remote.Data.(map[string]any)["bindings"].([]any)
	if len(bindings) != 1 || bindings[0].(map[string]any)["adapter"] != "openai" {
		t.Fatal("unexpected shared OpenAI profile", bindings)
	}
	call := func(name string, args any) any {
		t.Helper()
		return requireMCPResult(t, mcpCall(t, session, name, args)).Data
	}
	ctx := call("env_context", map[string]any{}).(map[string]any)
	if len(ctx["bindings"].([]any)) != 2 {
		t.Fatal("binding isolation", ctx)
	}
	results := call("env_search", map[string]any{"id": "sample", "query": "read"}).([]any)
	if len(results) != 1 || results[0].(map[string]any)["name"] != "files_read" {
		t.Fatal("keyword", results)
	}
	info := call("env_describe", map[string]any{"id": "sample", "tool": "work_batchrun"})
	if !strings.Contains(fmt.Sprint(info), "idempotency_key") || info.(map[string]any)["name"] != "work_batchrun" {
		t.Fatal("missing batch key", info)
	}
	if !strings.Contains(fmt.Sprint(call("env_skill", map[string]any{"id": "sample", "skill": "agent-files"})), "files_read") {
		t.Fatal("missing file skill")
	}
	list, err := session.ListResources(t.Context(), nil)
	if err != nil || len(list.Resources) != 3 {
		t.Fatal("expected environment, files, batch", list, err)
	}
	for _, resource := range list.Resources {
		if strings.Contains(resource.URI, "desktop") {
			t.Fatal("unavailable skill")
		}
	}
	skill, err := mcp.CallCustomMethod[*mcp.ReadResourceParams, *skillGetResult](t.Context(), session, "skills/get", &mcp.ReadResourceParams{URI: "skill://unimi-batch/SKILL.md"})
	if err != nil || skill.Skill.Frontmatter.Name != "unimi-batch" {
		t.Fatal("missing dynamic skill", err)
	}
	body, err := session.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: skill.Skill.URI})
	if err != nil || len(body.Contents) != 1 || !strings.Contains(body.Contents[0].Text, "work_batchrun") {
		t.Fatal("missing batch instructions", err)
	}
	step := func(tool string, params map[string]any) any { return map[string]any{"tool": tool, "args": params} }
	write := step("files_write", map[string]any{"path": "batch.txt", "content": "proof", "revision": ""})
	read := step("files_read", map[string]any{"path": "batch.txt"})
	submit := map[string]any{"id": "sample", "idempotency_key": "test-1", "steps": []any{write, read}}
	id := call("work_batchrun", submit).(map[string]any)["work"]
	claim := map[string]any{"id": "sample", "work": id}
	got := call("work_wait", claim).(map[string]any)
	if got["state"] != "succeeded" || !strings.Contains(fmt.Sprint(got["result"]), "proof") {
		t.Fatal("work result", got)
	}
	if id != call("work_batchrun", submit).(map[string]any)["work"] {
		t.Fatal("batch replay created a second work")
	}
	submit["steps"] = []any{read}
	if r := mcpCall(t, session, "work_batchrun", submit); r.Err == nil || r.Err.Reason != "work_request_mismatch" {
		t.Fatal("key conflict", r.Err)
	}
	for client, binding := range map[*mcp.ClientSession]string{session: "sibling", foreign: "foreign"} {
		for _, tool := range []string{"work_status", "work_wait", "work_cancel"} {
			if r := mcpCall(t, client, tool, map[string]any{"id": binding, "work": id}); r.Err == nil || r.Err.Reason != "work_binding_required" {
				t.Fatal("work leaked", tool, r.Err)
			}
		}
	}
	submit["idempotency_key"] = "stop-on-error"
	submit["steps"] = []any{write, step("files_write", map[string]any{"path": "unexpected", "content": "x", "revision": ""})}
	next := call("work_batchrun", submit).(map[string]any)["work"]
	failed := call("work_wait", map[string]any{"id": "sample", "work": next}).(map[string]any)
	if failed["state"] != "failed" {
		t.Fatal("expected write conflict", failed)
	}
	if _, err := os.Stat(filepath.Join(f.workspace, "unexpected")); !os.IsNotExist(err) {
		t.Fatal("continued after failure")
	}
	enable(false)
	if r := mcpCall(t, session, "work_batchrun", submit); r.Err == nil {
		t.Fatal("paused replay")
	}
}

// 使用合成图的 DSH 协议对端，覆盖 MCP、节点回连和真实 SSH 子系统，不接触用户桌面。
func TestCloudMCPImages(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("requires node for the synthetic DSH peer")
	}
	var img bytes.Buffer
	if err := png.Encode(&img, image.NewRGBA(image.Rect(0, 0, 1920, 960))); err != nil {
		t.Fatal(err)
	}
	program := filepath.Join(t.TempDir(), "synthetic.cjs")
	script := "#!" + node + "\n" + `
require('readline').createInterface({input:process.stdin}).on('line',line=>{
 const {id,method,params}=JSON.parse(line)
 if(id===undefined)return
 let result
 if(method==='initialize')result={protocolVersion:params.protocolVersion,capabilities:{tools:{}},serverInfo:{name:'dsh_cua',version:'1'}}
 else if(method==='tools/list') result={tools:['cua_get_api_reference','cua_reset','cua_run_code'].map(name=>({name,inputSchema:{type:'object'}}))}
 else result={content:params.name==='cua_run_code'?[{type:'image',mimeType:'image/png',data:'` + base64.StdEncoding.EncodeToString(img.Bytes()) + `'}]:[{type:'text',text:'ready'}]}
 console.log(JSON.stringify({jsonrpc:'2.0',id,result}))
})`
	if err := os.WriteFile(program, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	addr := pairingAddress(t)
	edge := httptest.NewTLSServer(httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: addr}))
	defer edge.Close()
	_, client, enable, _ := startCloudFixture(t, "/unused", cloudDesktopTest{program, edge, addr})
	ref := requireMCPResult(t, mcpCall(t, client, "desktop_cua_get_api_reference", map[string]any{"id": "sample"})).Data.(map[string]any)
	for _, mode := range []string{"original", "jpeg", "base64"} {
		args := map[string]any{"id": "sample", "session": ref["session"], "code": "inspect(1)", "description": "synthetic", "image_mode": mode}
		reply, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: "desktop_cua_run_code", Arguments: args})
		if err != nil || reply.IsError {
			t.Fatal(mode, err, reply)
		}
		var data []byte
		if mode == "base64" {
			var out struct{ Data desktopReply }
			raw, err := json.Marshal(reply.StructuredContent)
			if err != nil || json.Unmarshal(raw, &out) != nil || len(out.Data.Base64) != 1 || len(reply.Content) != 1 {
				t.Fatal("missing structured image")
			}
			data = out.Data.Base64[0].Data
			text := reply.Content[0].(*mcp.TextContent).Text
			if !strings.Contains(text, "image_info") || strings.Contains(text, base64.StdEncoding.EncodeToString(data)) {
				t.Fatal("base64 text projection")
			}
		} else {
			if len(reply.Content) != 2 {
				t.Fatal("missing image", mode)
			}
			block := reply.Content[1].(*mcp.ImageContent)
			data = block.Data
			if mode == "original" {
				if block.MIMEType != "image/png" || !bytes.Equal(data, img.Bytes()) {
					t.Fatal("original changed")
				}
				continue
			}
			if block.MIMEType != "image/jpeg" {
				t.Fatal(block.MIMEType)
			}
		}
		decoded, err := jpeg.Decode(bytes.NewReader(data))
		if err != nil || decoded.Bounds() != image.Rect(0, 0, 1600, 800) {
			t.Fatal("invalid resized JPEG", err)
		}
	}
	args := map[string]any{"id": "sample", "session": ref["session"], "code": "inspect(1)", "description": "synthetic"}
	reply, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: "desktop_cua_run_code", Arguments: args})
	if err != nil || reply.IsError || len(reply.Content) != 1 {
		t.Fatal("link response", err)
	}
	var out struct{ Data desktopReply }
	if json.Unmarshal([]byte(reply.Content[0].(*mcp.TextContent).Text), &out) != nil || len(out.Data.Links) != 1 {
		t.Fatal("missing text link")
	}
	link := out.Data.Links[0]
	if !strings.HasPrefix(link.URL, edge.URL+"/raw/") || link.ExpiresIn != 300 {
		t.Fatal("wrong URL or lifetime")
	}
	check := func(status int) {
		t.Helper()
		res, err := edge.Client().Get(link.URL)
		if err != nil {
			t.Fatal("fetch JPEG failed")
		}
		defer res.Body.Close()
		if res.StatusCode != status {
			t.Fatalf("JPEG HTTP %d, want %d", res.StatusCode, status)
		}
		if status == 200 {
			decoded, err := jpeg.Decode(res.Body)
			if err != nil || decoded.Bounds().Dx() != 1600 {
				t.Fatal("JPEG download", err)
			}
		}
	}
	check(200)
	requireMCPResult(t, mcpCall(t, client, "desktop_cua_reset", map[string]any{"id": "sample", "session": ref["session"]}))
	enable(false)
	check(404)
	enable(true)
	check(404)
}

func TestCloudWorkInterrupt(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("requires node for SSH fixture")
	}
	f, client, enable, _ := startCloudFixture(t, "/unused")
	call := func(tool string, in any) any {
		t.Helper()
		return requireMCPResult(t, mcpCall(t, client, tool, in)).Data
	}
	for _, how := range []string{"pause", "cancel", "admin"} {
		step := func(cmd string) any {
			return map[string]any{"tool": "ssh_exec", "args": map[string]any{"command": cmd}}
		}
		id := call("work_batchrun", map[string]any{"id": "sample", "idempotency_key": how, "steps": []any{step("touch " + how + "; sleep 10"), step("touch unexpected")}}).(map[string]any)["work"]
		deadline := time.Now().Add(4 * time.Second)
		for {
			if _, err := os.Stat(filepath.Join(f.workspace, how)); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("command did not start", call("work_status", map[string]any{"id": "sample", "work": id}))
			}
			time.Sleep(15 * time.Millisecond)
		}
		if !strings.Contains(fmt.Sprint(call("work_list", map[string]any{"id": "sample"})), fmt.Sprint(id)) {
			t.Fatal("not listed")
		}
		claim := map[string]any{"id": "sample", "work": id, "timeout": 3}
		switch how {
		case "pause":
			enable(false)
			enable(true)
		case "admin":
			checkCloudAdminCancel(t, f, id)
		default:
			call("work_cancel", map[string]any{"id": "sample", "work": id})
		}
		got := call("work_wait", claim).(map[string]any)
		if got["state"] != "unknown" {
			t.Fatal(how, got)
		}
		if result := mcpCall(t, client, "work_resume", map[string]any{"id": "sample", "work": id}); result.Err == nil || result.Err.Reason != "work_plan_unavailable" {
			t.Fatal("replayed interrupted operation", result.Err)
		}
		if _, err := os.Stat(filepath.Join(f.workspace, "unexpected")); !os.IsNotExist(err) {
			t.Fatal("executed next step")
		}
	}
}

func checkCloudAdminCancel(t *testing.T, f *cloudFixture, id any) {
	t.Helper()
	for _, binding := range []string{"sibling", "foreign", "sample"} {
		res := f.admin("env.inspect", map[string]any{"id": binding})
		if res.Err != nil {
			t.Fatal(res.Err)
		}
		data := res.Data.(map[string]any)
		workRows := data["work"].([]any)
		tools := data["tools"].([]any)
		if len(data["skills"].([]any)) == 0 || len(tools) == 0 {
			t.Fatal("empty catalog")
		}
		hasSSH := false
		for _, item := range tools {
			tool := item.(map[string]any)
			if tool["name"] == "ssh_exec" {
				hasSSH = true
			}
			if tool["input_schema"] == nil || tool["plugin"] == nil {
				t.Fatal("missing registration", tool)
			}
		}
		if hasSSH != (binding == "sample") {
			t.Fatal("wrong tools", binding)
		}
		cancel := map[string]any{"id": binding, "work": id}
		if binding != "sample" {
			if len(workRows) != 0 || f.admin("env.admin_cancel", cancel).Err == nil {
				t.Fatal("cross binding", binding)
			}
			continue
		}
		found := false
		for _, item := range workRows {
			row := item.(map[string]any)
			if row["id"] == id && row["name"] == "work_batchrun" {
				found = true
			}
			for k := range row {
				switch k {
				case "id", "name", "stage", "state", "created_at", "updated_at", "progress":
				default:
					t.Fatal("unexpected field", k)
				}
			}
		}
		if !found || f.admin("env.work_resume", cancel).Err == nil {
			t.Fatal("owner inspection or resume", workRows)
		}
		result := f.admin("env.admin_cancel", cancel)
		if result.Err != nil || result.Data.(map[string]any)["id"] != id {
			t.Fatal("admin cancel", result)
		}
	}
}

func TestCloudLongCommand(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("requires node for SSH fixture")
	}
	f, client, enable, foreign := startCloudFixture(t, "/unused")
	call := func(name string, args any) map[string]any {
		t.Helper()
		return requireMCPResult(t, mcpCall(t, client, name, args)).Data.(map[string]any)
	}
	submit := map[string]any{"id": "sample", "idempotency_key": "background-1", "command": "printf '开始'; echo once >>marker; sleep 11; printf 'done'"}
	id := call("work_run", submit)["work"]
	claim := map[string]any{"id": "sample", "work": id}
	wait := call("work_wait", map[string]any{"id": "sample", "work": id, "timeout": 1})
	if wait["state"] != "running" {
		t.Fatal(wait)
	}
	page := call("work_attach", claim)
	if page["text"] != "开始" || page["cursor"] != float64(6) {
		t.Fatal(page)
	}
	for _, name := range []string{"work_attach", "work_resume"} {
		if r := mcpCall(t, foreign, name, map[string]any{"id": "foreign", "work": id}); r.Err == nil || r.Err.Reason != "work_binding_required" {
			t.Fatal("foreign", name, r.Err)
		}
	}
	if call("work_resume", claim)["id"] != id || call("work_run", submit)["work"] != id {
		t.Fatal("work changed")
	}
	final := call("work_wait", map[string]any{"id": "sample", "work": id, "timeout": 16})
	if final["state"] != "succeeded" {
		t.Fatal(final)
	}
	tail := call("work_attach", map[string]any{"id": "sample", "work": id, "cursor": page["cursor"]})
	if tail["text"] != "done" || tail["cursor"] != float64(10) {
		t.Fatal(tail)
	}
	if call("work_resume", claim)["state"] != "succeeded" {
		t.Fatal("terminal replay")
	}
	if data, err := os.ReadFile(filepath.Join(f.workspace, "marker")); err != nil || string(data) != "once\n" {
		t.Fatal("duplicate execution", err)
	}
	enable(false)
	if r := mcpCall(t, client, "work_attach", claim); r.Err == nil {
		t.Fatal("paused stream")
	}
}

// 在临时数据库保存实际提交的计划，模拟第一步提交后、下一步开始前的停机。
func TestCloudRestartResume(t *testing.T) {
	f, client, enable, _ := startCloudFixture(t, "")
	db := nodeEntryDB(t, f.a)
	if _, err := db.Exec(`CREATE TABLE captured(work TEXT,plan TEXT);
 CREATE TRIGGER capture_plan AFTER INSERT ON work_plan BEGIN INSERT INTO captured VALUES(NEW.work,NEW.plan); END;`); err != nil {
		t.Fatal(err)
	}
	call := func(name string, args any) map[string]any {
		t.Helper()
		return requireMCPResult(t, mcpCall(t, client, name, args)).Data.(map[string]any)
	}
	submit := map[string]any{"id": "sample", "idempotency_key": "recover", "steps": []any{
		map[string]any{"tool": "files_write", "args": map[string]any{"path": "once.txt", "revision": "", "content": "first"}},
		map[string]any{"tool": "files_read", "args": map[string]any{"path": "once.txt"}},
	}}
	id := call("work_batchrun", submit)["work"]
	claim := map[string]any{"id": "sample", "work": id}
	if call("work_wait", claim)["state"] != "succeeded" {
		t.Fatal("initial plan failed")
	}
	f.stopA()
	for _, q := range []string{
		"UPDATE work SET state='running',result=NULL,ended_at=NULL WHERE id=?",
		"DELETE FROM work_attempt WHERE work=? AND ordinal=2",
		"INSERT INTO work_plan(work,plan) SELECT work,plan FROM captured WHERE work=?",
	} {
		if _, err := db.Exec(q, id); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(f.workspace, "once.txt"), []byte("second"), 0600); err != nil {
		t.Fatal(err)
	}
	client = f.restart()
	if mcpCall(t, client, "work_resume", claim).Err == nil {
		t.Fatal("restart must pause binding")
	}
	enable(true)
	if call("work_status", claim)["state"] != "unknown" {
		t.Fatal("expected interrupted plan")
	}
	if call("work_resume", claim)["id"] != id {
		t.Fatal("work id changed")
	}
	final := call("work_wait", claim)
	if final["state"] != "succeeded" || final["name"] != "work_batchrun" || !strings.Contains(fmt.Sprint(final["result"]), "second") {
		t.Fatal("restart failed", final)
	}
}

// 分别切断 SSH 所在的节点链路和整个入口进程，执行端 UnimiSSH 始终独立存活。
func TestCloudRemoteJobReconnect(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("requires node for SSH fixture")
	}
	for _, mode := range []string{"entry", "peer", "lost-receipt"} {
		t.Run(mode, func(t *testing.T) {
			entry := mode != "peer"
			f, client, enable, _ := startCloudFixture(t, "/unused")
			call := func(name string, args any) map[string]any {
				t.Helper()
				return requireMCPResult(t, mcpCall(t, client, name, args)).Data.(map[string]any)
			}
			step := func(cmd string) any {
				return map[string]any{"tool": "ssh_exec", "args": map[string]string{"command": cmd}}
			}
			submit := map[string]any{"id": "sample", "idempotency_key": "offline", "steps": []any{
				step("printf first"),
				step("echo once >>marker; printf begin; for i in {1..120}; do test -e release && break; sleep 0.1; done; printf end; touch completed"),
				step("printf last"),
			}}
			id := call("work_batchrun", submit)["work"]
			claim := map[string]any{"id": "sample", "work": id}
			deadline := time.Now().Add(5 * time.Second)
			for call("work_attach", claim)["text"] != "firstbegin" {
				if time.Now().After(deadline) {
					t.Fatal("no initial output", call("work_status", claim))
				}
				time.Sleep(30 * time.Millisecond)
			}
			if entry {
				f.stopA()
			} else {
				f.stopB()
			}
			if err := os.WriteFile(filepath.Join(f.workspace, "release"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			deadline = time.Now().Add(3 * time.Second)
			for {
				if _, err := os.Stat(filepath.Join(f.workspace, "completed")); err == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("command died with SSH connection")
				}
				time.Sleep(20 * time.Millisecond)
			}
			if mode == "lost-receipt" {
				f.restartSSH()
			}
			if entry {
				client = f.restart()
				if mcpCall(t, client, "work_resume", claim).Err == nil {
					t.Fatal("paused grant accepted")
				}
				enable(true)
				if mode == "entry" {
					f.allow(t)
					call("work_resume", claim)
					if denied := call("work_wait", claim); denied["state"] != "unknown" {
						t.Fatal("observing without a delegation finalized the command", denied)
					}
					f.allow(t, "read", "write")
				}
			} else {
				f.restartPeer()
			}
			if got := call("work_resume", claim); got["id"] != id {
				t.Fatal("new work", got)
			}
			final := call("work_wait", claim)
			if mode == "lost-receipt" {
				if final["state"] != "unknown" || call("work_attach", claim)["text"] != "firstbegin" {
					t.Fatal("replayed without remote receipt", final)
				}
				if data, err := os.ReadFile(filepath.Join(f.workspace, "marker")); err != nil || string(data) != "once\n" {
					t.Fatal("command repeated", err)
				}
				return
			}
			if final["state"] != "succeeded" {
				t.Fatal("not resumed", final)
			}
			if text := call("work_attach", claim)["text"]; text != "firstbeginendlast" {
				t.Fatal("incorrect merged output", text)
			}
			if data, err := os.ReadFile(filepath.Join(f.workspace, "marker")); err != nil || string(data) != "once\n" {
				t.Fatal("command repeated", err)
			}
		})
	}
}
