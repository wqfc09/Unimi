package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
)

type mcpFixture struct {
	home, workspace, address string
	stop                     func()
}

func setupMCP(t *testing.T) *mcpFixture {
	t.Helper()
	root, err := os.MkdirTemp("/tmp", "unimi-mcp-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	f := &mcpFixture{home: root + "/h", workspace: root + "/w", address: pairingAddress(t)}
	for _, dir := range []string{f.workspace, f.workspace + "/alpha", f.workspace + "/beta"} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for path, content := range map[string]string{f.workspace + "/alpha/data.txt": "alpha private file", f.workspace + "/beta/data.txt": "beta private file", f.workspace + "/unregistered.txt": "unregistered"} {
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	f.stop = nodeEntryService(t, f.home, "node_mcp", f.workspace, ServeOptions{MCPListen: f.address})
	for _, name := range []string{"alpha", "beta"} {
		request := nodeEntryRequest("workspace.register", map[string]any{"workspace": "ws_" + name, "label": name, "kind": "plain", "node": "node_mcp", "path": name, "path_name": name})
		request.IdempotencyKey = "mcp-register-" + name
		nodeEntryLocal(t, f.home, request)
	}
	return f
}
func (f *mcpFixture) issue(t *testing.T, label, profile, workspace string, risks ...op.Risk) ClientKeyResponse {
	t.Helper()
	scope := authz.TokenScope{Workspace: workspace, Risk: risks}
	if workspace == "" {
		scope.Node = "node_mcp"
	}
	issued, err := IssueClientKey(context.Background(), f.home, authz.TokenIssueOptions{Label: label, RunProfile: profile, Scopes: []authz.TokenScope{scope}, ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal("issue key", err)
	}
	return issued
}

type mcpKeyTransport struct {
	key           string
	base          http.RoundTripper
	legacySession string
	origin        string
}

func (t *mcpKeyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	clone := r.Clone(r.Context())
	clone.Header = r.Header.Clone()
	clone.Header.Set("Authorization", "Bearer "+t.key)
	if t.legacySession != "" {
		clone.Header.Set("Mcp-Session-Id", t.legacySession)
	}
	if t.origin != "" {
		clone.Header.Set("Origin", t.origin)
	}
	return t.base.RoundTrip(clone)
}
func (f *mcpFixture) connect(t *testing.T, key, version string) *mcp.ClientSession {
	t.Helper()
	transport := &http.Transport{Proxy: nil}
	t.Cleanup(transport.CloseIdleConnections)
	client := mcp.NewClient(&mcp.Implementation{Name: "unimi-mcp-acceptance", Version: "1"}, nil)
	if err := mcp.AddSendingCustomMethod[*mcp.ReadResourceParams, *skillGetResult](client, "skills/get"); err != nil {
		t.Fatal(err)
	}
	session, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: "http://" + f.address + "/mcp", HTTPClient: &http.Client{Transport: &mcpKeyTransport{key: key, base: transport, legacySession: "old-session-is-not-auth"}, Timeout: 20 * time.Second}, DisableStandaloneSSE: true, MaxRetries: -1}, &mcp.ClientSessionOptions{ProtocolVersion: version})
	if err != nil {
		t.Fatal("official MCP client connect", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}
func mcpCall(t *testing.T, session *mcp.ClientSession, name string, args any) op.Result {
	t.Helper()
	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatal("MCP call protocol error", name, err)
	}
	data, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var operation op.Result
	if err := json.Unmarshal(data, &operation); err != nil {
		t.Fatal(err)
	}
	if result.IsError != (operation.Err != nil) {
		t.Fatal("tool error indicator differs from operation error")
	}
	if len(result.Content) != 1 {
		t.Fatal("missing JSON text result")
	}
	text, ok := result.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatal("missing JSON text content")
	}
	var textValue any
	if err := json.Unmarshal([]byte(text.Text), &textValue); err != nil {
		t.Fatal(err)
	}
	canonical, _ := json.Marshal(textValue)
	if !bytes.Equal(canonical, data) {
		t.Fatal("text and structuredContent differ semantically")
	}
	return operation
}
func mcpInvoke(t *testing.T, session *mcp.ClientSession, name string, args any) op.Result {
	t.Helper()
	return mcpCall(t, session, "op.invoke", map[string]any{"name": name, "args": args})
}
func requireMCPResult(t *testing.T, result op.Result) op.Result {
	t.Helper()
	if result.Err != nil {
		t.Fatal(result.Err)
	}
	return result
}

func TestMCPKeysScopesDiscoveryAndRevocation(t *testing.T) {
	f := setupMCP(t)
	a := f.issue(t, "alpha-client", "default", "ws_alpha", op.RiskRead, op.RiskWrite, op.RiskExec)
	b := f.issue(t, "beta-reader", "read_only", "ws_beta", op.RiskRead)
	if a.Key == b.Key || a.Client.ID == b.Client.ID {
		t.Fatal("clients did not receive independent credentials")
	}
	sa, sb := f.connect(t, a.Key, "2026-07-28"), f.connect(t, b.Key, "2025-11-25")
	tools, err := sa.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]*mcp.Tool{}
	for _, tool := range tools.Tools {
		names[tool.Name] = tool
	}
	for _, name := range []string{"fs.read", "fs.write", "tools.search", "op.invoke"} {
		if names[name] == nil {
			t.Fatal("implemented visible tool missing", name)
		}
	}
	if names["exec.run"] != nil || names["authz.client.issue"] != nil || names["node.invite"] != nil {
		t.Fatal("keyed or secret operation exposed as direct tool")
	}
	if !names["fs.read"].Annotations.ReadOnlyHint || names["fs.write"].Annotations.ReadOnlyHint || names["op.invoke"].Annotations.ReadOnlyHint {
		t.Fatal("tool risk annotations do not reflect behavior")
	}
	betaTools, err := sb.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range betaTools.Tools {
		if tool.Name == "fs.write" {
			t.Fatal("read-only client discovered direct write")
		}
	}
	search := requireMCPResult(t, mcpCall(t, sa, "tools.search", map[string]any{"query": "exec.run"}))
	encoded, _ := json.Marshal(search.Data)
	var found []op.Description
	if err := json.Unmarshal(encoded, &found); err != nil || len(found) != 0 {
		t.Fatal("API key discovered unavailable host execution", err)
	}
	marker := filepath.Join(f.workspace, "alpha", "must-not-exec")
	blockedExec := mcpCall(t, sa, "op.invoke", map[string]any{"name": "exec.run", "args": map[string]any{"workspace": "ws_alpha", "node": "node_mcp", "view": "live", "argv": []string{"/usr/bin/touch", marker}}, "idempotency_key": "mcp-exec-unavailable"})
	if blockedExec.Err == nil || blockedExec.Err.Reason != "sandbox_execution_unavailable" {
		t.Fatal("API key reached unsandboxed execution", blockedExec.Err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("blocked MCP execution created marker", err)
	}
	started := requireMCPResult(t, mcpCall(t, sa, "session.start", map[string]any{"workspace": "ws_alpha", "external_ref": "mcp-client-alpha"}))
	sessionData := started.Data.(map[string]any)["session"].(map[string]any)
	if sessionData["client"] != a.Client.ID || sessionData["workspace"] != "ws_alpha" {
		t.Fatal("session did not bind token client and scope")
	}
	path := "unimi://mcp/alpha/data.txt"
	local := nodeEntryLocal(t, f.home, nodeEntryRequest("fs.read", map[string]any{"path": path}))
	remote := requireMCPResult(t, mcpCall(t, sa, "fs.read", map[string]any{"path": path}))
	localData, _ := json.Marshal(local.Data)
	remoteData, _ := json.Marshal(remote.Data)
	if !bytes.Equal(localData, remoteData) {
		t.Fatal("CLI and MCP operation data differ")
	}
	missing := "unimi://mcp/alpha/missing.txt"
	localMissing, err := Call(context.Background(), f.home, nodeEntryRequest("fs.read", map[string]any{"path": missing}))
	if err != nil {
		t.Fatal(err)
	}
	mcpMissing := mcpCall(t, sa, "fs.read", map[string]any{"path": missing})
	if localMissing.Err == nil || mcpMissing.Err == nil || localMissing.Err.Code != mcpMissing.Err.Code || localMissing.Err.Reason != mcpMissing.Err.Reason {
		t.Fatal("CLI/MCP error contract differs")
	}
	denied := mcpInvoke(t, sa, "fs.read", map[string]any{"path": "unimi://mcp/beta/data.txt"})
	if denied.Err == nil || denied.Err.Code != errs.PermissionDenied {
		t.Fatal("workspace scope crossed")
	}
	denied = mcpInvoke(t, sa, "fs.read", map[string]any{"path": f.workspace + "/unregistered.txt"})
	if denied.Err == nil || denied.Err.Code != errs.PermissionDenied {
		t.Fatal("unregistered file was readable with scoped key")
	}
	betaRead := requireMCPResult(t, mcpCall(t, sb, "fs.read", map[string]any{"path": "unimi://mcp/beta/data.txt"}))
	denied = mcpInvoke(t, sb, "fs.write", map[string]any{"path": "unimi://mcp/beta/data.txt", "content": "must-not-write", "if_revision": betaRead.Data.(map[string]any)["revision"]})
	if denied.Err == nil || denied.Err.Code != errs.PermissionDenied {
		t.Fatal("op.invoke bypassed read-only profile")
	}
	forged := mcpCall(t, sa, "op.invoke", map[string]any{"name": "fs.read", "args": map[string]any{"path": "unimi://mcp/beta/data.txt"}, "principal": b.Client.Principal, "target": "node_mcp"})
	if forged.Err == nil || forged.Err.Code != errs.InvalidInput {
		t.Fatal("self-reported identity/target accepted")
	}
	for _, name := range []string{"authz.client.issue", "node.invite"} {
		result := mcpInvoke(t, sa, name, map[string]any{})
		if result.Err == nil {
			t.Fatal("MCP accessed secret issuance", name)
		}
	}
	requireMCPResult(t, mcpInvoke(t, sa, "op.status", map[string]any{"op": remote.Op}))
	otherClientStatus := mcpInvoke(t, sb, "op.status", map[string]any{"op": remote.Op})
	if otherClientStatus.Err == nil || otherClientStatus.Err.Code != errs.PermissionDenied {
		t.Fatal("key crossed its project scope to read operation status")
	}
	c := f.issue(t, "alpha-reader", "read_only", "ws_alpha", op.RiskRead)
	sc := f.connect(t, c.Key, "2026-07-28")
	requireMCPResult(t, mcpInvoke(t, sc, "op.status", map[string]any{"op": remote.Op}))
	denied = mcpInvoke(t, sa, "op.trace", map[string]any{"op": remote.Op})
	if denied.Err == nil || denied.Err.Code != errs.PermissionDenied {
		t.Fatal("scoped trace exposed unrelated history")
	}
	if result, err := RevokeClientKey(context.Background(), f.home, a.Client.ID); err != nil || result.Err != nil {
		t.Fatal("revoke alpha client", err)
	}
	if _, err := sa.ListTools(context.Background(), nil); err == nil {
		t.Fatal("revoked key reused its old MCP client session")
	}
	requireMCPResult(t, mcpCall(t, sb, "fs.read", map[string]any{"path": "unimi://mcp/beta/data.txt"}))
	metadata, err := ListClientKeys(context.Background(), f.home)
	if err != nil || metadata.Err != nil {
		t.Fatal("client metadata", err)
	}
	encoded, _ = json.Marshal(metadata)
	if bytes.Contains(encoded, []byte(a.Key)) || bytes.Contains(encoded, []byte(b.Key)) || bytes.Contains(encoded, []byte(c.Key)) || bytes.Contains(encoded, []byte(`"hash"`)) {
		t.Fatal("client list exposed credential material")
	}
	f.stop()
	for _, key := range []string{a.Key, b.Key, c.Key} {
		raw, err := base64.RawURLEncoding.DecodeString(key)
		if err != nil {
			t.Fatal(err)
		}
		if err := filepath.WalkDir(f.home, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if bytes.Contains(data, []byte(key)) || bytes.Contains(data, raw) {
				t.Errorf("API key persisted in %s", path)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMCPHTTPProtocolAndLoopbackBoundaries(t *testing.T) {
	f := setupMCP(t)
	key := f.issue(t, "protocol-client", "read_only", "", op.RiskRead)
	session := f.connect(t, key.Key, "2026-07-28")
	if _, err := session.ListTools(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"jsonrpc":"2.0","id":17,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"fixture","version":"1"},"io.modelcontextprotocol/clientCapabilities":{}}}}`)
	send := func(method, path, host, origin, credential, version, mcpMethod string) (int, http.Header) {
		t.Helper()
		request, err := http.NewRequest(method, "http://"+f.address+path, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if host != "" {
			request.Host = host
		}
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Accept", "application/json, text/event-stream")
		if origin != "" {
			request.Header.Set("Origin", origin)
		}
		if credential != "" {
			request.Header.Set("Authorization", "Bearer "+credential)
		}
		request.Header.Set("MCP-Protocol-Version", version)
		request.Header.Set("Mcp-Method", mcpMethod)
		request.Header.Set("Mcp-Session-Id", "a-previous-session-cannot-authorize")
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		_, _ = io.Copy(io.Discard, response.Body)
		return response.StatusCode, response.Header
	}
	for _, test := range []struct {
		method, path, host, origin, credential, version, mcpMethod string
		want                                                       int
	}{
		{"POST", "/mcp", "", "", "", "2026-07-28", "tools/list", 401},
		{"POST", "/mcp", "evil.test", "", key.Key, "2026-07-28", "tools/list", 403},
		{"POST", "/mcp", "", "https://evil.test", key.Key, "2026-07-28", "tools/list", 403},
		{"POST", "/mcp?access_token=forbidden-query", "", "", key.Key, "2026-07-28", "tools/list", 403},
		{"POST", "/mcp", "", "http://" + f.address, key.Key, "2026-07-28", "tools/list", 200},
		{"POST", "/mcp", "", "", key.Key, "2025-11-25", "tools/list", 400},
		{"POST", "/mcp", "", "", key.Key, "2026-07-28", "tools/call", 400},
		{"GET", "/mcp", "", "", key.Key, "2026-07-28", "tools/list", 405},
		{"DELETE", "/mcp", "", "", key.Key, "2026-07-28", "tools/list", 405},
		{"POST", "/client/issue", "", "", key.Key, "2026-07-28", "tools/list", 404},
	} {
		status, headers := send(test.method, test.path, test.host, test.origin, test.credential, test.version, test.mcpMethod)
		if status != test.want {
			t.Errorf("%s %s protocol boundary: got %d want %d", test.method, test.path, status, test.want)
		}
		if status == 200 && (headers.Get("Mcp-Session-Id") != "" || !strings.HasPrefix(headers.Get("Content-Type"), "application/json")) {
			t.Error("stateless JSON response contract changed")
		}
	}
	if result, err := RevokeClientKey(context.Background(), f.home, key.Client.ID); err != nil || result.Err != nil {
		t.Fatal(err)
	}
	if status, _ := send("POST", "/mcp", "", "", key.Key, "2026-07-28", "tools/list"); status != 401 {
		t.Fatal("old session authorized a revoked key", status)
	}
	for _, address := range []string{"0.0.0.0:9444", "localhost:9444", "127.0.0.2:9444", "[::]:9444"} {
		if validateMCPListen(address) == nil {
			t.Fatal("nonliteral loopback MCP bind allowed", address)
		}
	}
}
