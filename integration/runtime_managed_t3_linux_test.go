//go:build sandboxintegration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	rt "github.com/wqfc09/unimi/core/contract/roles/runtime"
	role "github.com/wqfc09/unimi/core/contract/roles/sandbox"
	runtimet3 "github.com/wqfc09/unimi/plugins/runtime-t3"
	"github.com/wqfc09/unimi/plugins/sandbox"
	"github.com/wqfc09/unimi/plugins/sandbox/egress"
)

const managedT3Commit = "a09aef3287d29f74e2270fae05ab0cef8202cfa1"

type managedT3Paths struct {
	node, bridge, mirror, piModules, piCLI   string
	loader, libraries, helper, bwrap, cgroup string
}

func managedT3Path(t *testing.T, name string, directory bool) string {
	t.Helper()
	value := os.Getenv(name)
	if !filepath.IsAbs(value) {
		t.Fatalf("%s must be an absolute path from this Linux runtime bundle", name)
	}
	canonical, err := filepath.EvalSymlinks(value)
	if err != nil {
		t.Fatalf("resolve %s: %v", name, err)
	}
	info, err := os.Stat(canonical)
	if err != nil || directory && !info.IsDir() || !directory && !info.Mode().IsRegular() {
		t.Fatalf("%s has the wrong file type: %s", name, canonical)
	}
	return canonical
}

func managedT3Within(parent, child string) bool {
	relative, err := filepath.Rel(parent, child)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) && !filepath.IsAbs(relative)
}

func managedT3ReadOnly(paths ...string) []string {
	result := make([]string, 0, len(paths))
	for _, candidate := range paths {
		covered := false
		for _, existing := range result {
			if managedT3Within(existing, candidate) {
				covered = true
				break
			}
		}
		if covered {
			continue
		}
		kept := result[:0]
		for _, existing := range result {
			if !managedT3Within(candidate, existing) {
				kept = append(kept, existing)
			}
		}
		result = append(kept, candidate)
	}
	return result
}

func managedT3DiagnosticLogs(directory, runtimeToken string) string {
	const maxLogBytes = 12 << 10
	var output strings.Builder
	for _, name := range []string{"worker.log", "supervisor.log"} {
		file, err := os.Open(filepath.Join(directory, name))
		if err != nil {
			continue
		}
		info, err := file.Stat()
		if err != nil {
			_ = file.Close()
			continue
		}
		if info.Size() > maxLogBytes {
			_, _ = file.Seek(info.Size()-maxLogBytes, 0)
		}
		data, readErr := io.ReadAll(file)
		_ = file.Close()
		if readErr != nil {
			continue
		}
		text := string(data)
		for _, secret := range []string{runtimeToken, "fixture-model-key", "fixture-mcp-key"} {
			if secret != "" {
				text = strings.ReplaceAll(text, secret, "<redacted>")
			}
		}
		fmt.Fprintf(&output, "--- %s ---\n%s\n", name, text)
	}
	if output.Len() == 0 {
		return "(no supervisor logs found)"
	}
	return output.String()
}

func TestLinuxSandboxManagedT3Ready(t *testing.T) {
	paths := managedT3Paths{
		node:      managedT3Path(t, "UNIMI_NODE", false),
		bridge:    managedT3Path(t, "UNIMI_BRIDGE_DIR", true),
		mirror:    managedT3Path(t, "UNIMI_T3_WORK_DIR", true),
		piModules: managedT3Path(t, "UNIMI_PI_NODE_MODULES", true),
		loader:    managedT3Path(t, "UNIMI_LD_SO", false),
		libraries: managedT3Path(t, "UNIMI_LIB_DIR", true),
		helper:    managedT3Path(t, "UNIMI_SUPERVISOR_PATH", false),
		bwrap:     managedT3Path(t, "UNIMI_BWRAP_PATH", false),
		cgroup:    managedT3Path(t, "UNIMI_CGROUP_PARENT", true),
	}
	piBin := os.Getenv("UNIMI_PI_BIN")
	if !filepath.IsAbs(piBin) {
		t.Fatal("UNIMI_PI_BIN must name the absolute Pi package executable")
	}
	piBin, err := filepath.Abs(piBin)
	if err != nil {
		t.Fatal(err)
	}
	paths.piCLI, err = filepath.EvalSymlinks(piBin)
	if err != nil || !managedT3Within(paths.piModules, paths.piCLI) {
		t.Fatalf("Pi executable must resolve inside UNIMI_PI_NODE_MODULES: %s (%v)", paths.piCLI, err)
	}
	if info, err := os.Stat(paths.piCLI); err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		t.Fatalf("Pi package entry is not executable: %s (%v)", paths.piCLI, err)
	}
	if filepath.Clean(paths.mirror) != filepath.Join(paths.bridge, ".work") {
		t.Fatalf("UNIMI_T3_WORK_DIR must be the fixed mirror inside UNIMI_BRIDGE_DIR: %s", paths.mirror)
	}
	for _, relative := range []string{"entry.mjs", "worker.mjs", "managed-runtime.mjs", "sandbox-binding.mjs", ".work/node_modules", ".work/packages/t3-pi-probe/package.json"} {
		if _, err := os.Stat(filepath.Join(paths.bridge, relative)); err != nil {
			t.Fatalf("T3 bundle is incomplete at %s: %v", relative, err)
		}
	}
	marker, err := os.ReadFile(filepath.Join(paths.mirror, ".unimi-t3-bridge-owner"))
	if err != nil || string(marker) != managedT3Commit+"\ncomplete\n" {
		t.Fatalf("T3 mirror is not the fixed completed commit: %v", err)
	}
	if _, err := os.Stat(filepath.Join(paths.piModules, "@earendil-works/pi-coding-agent/package.json")); err != nil {
		t.Fatalf("Pi 1.4 package is missing from UNIMI_PI_NODE_MODULES: %v", err)
	}
	if output, err := exec.Command(paths.node, "--version").Output(); err != nil || strings.TrimSpace(string(output)) != "v26.12.1" {
		t.Fatalf("Pi child must be able to execute the pinned Node directly: %q (%v)", strings.TrimSpace(string(output)), err)
	}
	if output, err := exec.Command(paths.loader, "--library-path", paths.libraries, paths.node, "--version").Output(); err != nil || strings.TrimSpace(string(output)) != "v26.12.1" {
		t.Fatalf("worker Node loader setup is invalid: %q (%v)", strings.TrimSpace(string(output)), err)
	}

	root, err := os.MkdirTemp("", "unimi-managed-t3-")
	if err != nil {
		t.Fatal(err)
	}
	work, home, control := filepath.Join(root, "work"), filepath.Join(root, "home"), filepath.Join(root, "control")
	for _, directory := range []string{work, home, control} {
		if err := os.Mkdir(directory, 0700); err != nil {
			t.Fatal(err)
		}
	}
	piConfig, piSessions := filepath.Join(home, "pi-config"), filepath.Join(home, "pi-sessions")
	if err := os.Mkdir(piConfig, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(piSessions, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(work, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	models := map[string]any{"providers": map[string]any{"magpie": map[string]any{
		"name": "Magpie fixture", "baseUrl": "https://model-fake.invalid/runs/no-model/v1", "api": "openai-responses",
		"apiKey": "$UNIMI_MODEL_API_KEY", "authHeader": true,
		"compat": map[string]any{"supportsReasoningEffort": true, "thinkingFormat": "openai"},
		"models": []any{map[string]any{"id": "group/cheap", "name": "Cheap", "reasoning": true,
			"contextWindow": 8192, "maxTokens": 512, "thinkingLevelMap": map[string]string{"high": "high"}}},
	}}}
	modelBytes, err := json.Marshal(models)
	if err != nil {
		t.Fatal(err)
	}
	modelFile := filepath.Join(piConfig, "models.json")
	if err := os.WriteFile(modelFile, modelBytes, 0400); err != nil {
		t.Fatal(err)
	}
	piLauncher := fmt.Sprintf("#!%s\nconst { spawnSync } = require('node:child_process');\nconst child = spawnSync(process.execPath, [%q, ...process.argv.slice(2)], { stdio: 'inherit' });\nif (child.error) { process.stderr.write(child.error.message + '\\n'); process.exitCode = 1; } else process.exitCode = child.status ?? 1;\n", paths.node, paths.piCLI)
	if strings.ContainsAny(paths.node, " \t\n") {
		t.Fatal("UNIMI_NODE path must not contain whitespace for the Pi launcher shebang")
	}
	if err := os.WriteFile(filepath.Join(work, "bin", "pi"), []byte(piLauncher), 0700); err != nil {
		t.Fatal(err)
	}

	var mcpCalls atomic.Int64
	mcpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/mcp" || r.Header.Get("Authorization") != "Bearer fixture-mcp-key" {
			http.Error(w, "fixture MCP request rejected", http.StatusForbidden)
			return
		}
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, "invalid JSON-RPC", http.StatusBadRequest)
			return
		}
		mcpCalls.Add(1)
		if len(request.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		result := map[string]any{}
		switch request.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]string{"name": "unimi-fixture", "version": "0"}}
		case "tools/list":
			result = map[string]any{"tools": []any{}}
		case "resources/list":
			result = map[string]any{"resources": []any{}}
		case "prompts/list":
			result = map[string]any{"prompts": []any{}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
	}))
	mcpAddress, err := url.Parse(mcpServer.URL)
	if err != nil {
		mcpServer.Close()
		t.Fatal(err)
	}
	mcpHost, mcpPortText, err := net.SplitHostPort(mcpAddress.Host)
	if err != nil {
		mcpServer.Close()
		t.Fatal(err)
	}
	mcpPort, err := strconv.Atoi(mcpPortText)
	if err != nil || mcpPort < 1 || mcpPort > 65535 {
		mcpServer.Close()
		t.Fatalf("invalid local MCP fixture port: %q", mcpPortText)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	var handle role.Handle
	var client *runtimet3.Client
	var runtimeToken string
	stage := "supervisor_create"
	t.Cleanup(func() {
		if client != nil {
			_ = client.Close()
		}
		mcpServer.Close()
		if handle.ID == "" {
			_ = os.RemoveAll(root)
			return
		}
		cleanup, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		if err := sandbox.StopLinuxSupervisor(cleanup, handle, 2*time.Second); err != nil {
			t.Errorf("managed T3 cleanup stop unconfirmed at %s (stage %s): %v", root, stage, err)
			t.Logf("retained failed fixture at %s; stage=%s\n%s", root, stage, managedT3DiagnosticLogs(filepath.Dir(handle.Socket), runtimeToken))
			return
		}
		observed, err := sandbox.InspectLinuxSupervisor(cleanup, handle)
		if err != nil || observed.Alive || len(observed.Processes) != 0 {
			t.Errorf("managed T3 cgroup did not confirm empty at %s: alive=%v processes=%d err=%v", root, observed.Alive, len(observed.Processes), err)
			t.Logf("retained failed fixture at %s; stage=%s\n%s", root, stage, managedT3DiagnosticLogs(filepath.Dir(handle.Socket), runtimeToken))
			return
		}
		if err := sandbox.CloseLinuxSupervisor(cleanup, handle); err != nil {
			t.Errorf("managed T3 supervisor close unconfirmed at %s: %v", root, err)
			t.Logf("retained failed fixture at %s; stage=%s\n%s", root, stage, managedT3DiagnosticLogs(filepath.Dir(handle.Socket), runtimeToken))
			return
		}
		if t.Failed() {
			t.Logf("retained failed fixture at %s; cleanup confirmed; stage=%s\n%s", root, stage, managedT3DiagnosticLogs(filepath.Dir(handle.Socket), runtimeToken))
			return
		}
		if err := os.RemoveAll(root); err != nil {
			t.Errorf("remove completed managed T3 fixture: %v", err)
		}
	})

	piPath := filepath.Join(work, "bin")
	readOnly := managedT3ReadOnly(paths.libraries, paths.loader, paths.node, paths.bridge, paths.piModules)
	spec := role.Spec{
		View:    role.View{ReadOnly: readOnly, ReadWrite: []string{work, home}, Workdir: work},
		Network: role.NetSpec{Policy: "unimi_only"},
		Limits:  role.Limits{MemoryBytes: 768 << 20, Processes: 64},
	}
	config := sandbox.LinuxSupervisorConfig{
		HelperPath: paths.helper, BubblewrapPath: paths.bwrap, CgroupParent: paths.cgroup, RuntimeParent: control,
		UnimiEndpoints: []egress.Endpoint{{Host: mcpHost, Port: uint16(mcpPort)}},
	}
	handle, err = sandbox.CreateLinuxSupervisor(ctx, config, spec)
	if handle.ID != "" {
		data, marshalErr := json.Marshal(handle)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		if err := os.WriteFile(filepath.Join(root, "handle.json"), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	access, err := sandbox.LinuxRuntimeAccess(ctx, handle)
	if err != nil || access.State.WorkerReady || len(access.Token) != 64 {
		t.Fatal("new supervisor did not provide an unpaired runtime endpoint", err)
	}
	runtimeToken = access.Token
	if access.ScopeSocketPath != "/run/unimi/scope.sock" || access.ScopeHelperPath != "/run/unimi/unimi-sandbox" {
		t.Fatal("supervisor did not expose the fixed Linux scope bindings")
	}
	if info, err := os.Stat(filepath.Join(filepath.Dir(handle.Socket), "scope.sock")); err != nil || info.Mode()&os.ModeSocket == 0 {
		t.Fatalf("Linux scope socket is unavailable: %v", err)
	}
	if info, err := os.Stat(paths.helper); err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		t.Fatalf("Linux scope helper is unavailable: %v", err)
	}
	pathEnv := strings.Join([]string{piPath, filepath.Dir(paths.node)}, string(os.PathListSeparator))
	workerEnv := map[string]string{
		"HOME": home, "PATH": pathEnv, "TMPDIR": "/run/unimi-tmp", "LANG": "C.UTF-8",
		"PI_CODING_AGENT_DIR": piConfig, "PI_CODING_AGENT_SESSION_DIR": piSessions,
		"PI_SKIP_VERSION_CHECK": "1", "PI_TELEMETRY": "0", "UNIMI_MODEL_API_KEY": "fixture-model-key",
	}
	argv := []string{paths.loader, "--library-path", paths.libraries, paths.node, filepath.Join(paths.bridge, "entry.mjs")}
	if _, err := sandbox.StartLinuxSupervisor(ctx, handle, argv, workerEnv); err != nil {
		t.Fatal("actual T3 entry worker did not start", err)
	}
	stage = "worker_handshake"
	for {
		current, err := sandbox.LinuxRuntimeAccess(ctx, handle)
		if err != nil {
			t.Fatal(err)
		}
		if current.CoreSocket != access.CoreSocket || current.Token != access.Token || current.ScopeSocketPath != access.ScopeSocketPath {
			t.Fatal("managed T3 runtime identity or scope binding changed")
		}
		if current.State.WorkerReady {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("actual entry did not complete broker authentication")
		case <-time.After(25 * time.Millisecond):
		}
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", access.CoreSocket)
	if err != nil {
		t.Fatal(err)
	}
	client, err = runtimet3.New(ctx, conn, access.Token)
	if err != nil {
		t.Fatal("runtime-t3 handshake rejected the actual managed worker", err)
	}
	if info := client.Info(); info.Name != "runtime-t3" || !info.Caps.Turns.BackgroundWork || len(info.Caps.Approvals.NativeModes) == 0 {
		t.Fatalf("managed worker advertised incomplete capabilities: %+v", info)
	}
	probe, err := client.Probe(ctx)
	if err != nil || !probe.Ready {
		t.Fatalf("actual managed T3 worker is not ready: %+v (%v)", probe, err)
	}
	stage = "managed_session"
	thread, err := client.StartThread(ctx, rt.ThreadSpec{
		Identity: "agt_linux_managed_t3_fixture", Workdir: work,
		Model:  rt.ModelRef{Route: "group/cheap", Model: "magpie/group/cheap", BaseURL: "https://model-fake.invalid/runs/no-model/v1", Proto: "openai.responses", Token: "fixture-model-key"},
		Policy: rt.RuntimePolicy{Mode: "approval-required", Sandbox: "bwrap"},
		MCP:    []rt.MCPServer{{Name: "unimi", URL: mcpServer.URL + "/mcp", Headers: map[string]string{"Authorization": "Bearer fixture-mcp-key"}}},
	})
	if err != nil {
		t.Fatal("T3 no-turn session could not start with the real Pi package and Linux AgentScope", err)
	}
	if err := client.EndThread(ctx, thread); err != nil {
		t.Fatal("T3 no-turn session did not close its real Pi/AgentScope scope", err)
	}
	stage = "verified"
	probe, err = client.Probe(ctx)
	if err != nil || !probe.Ready {
		t.Fatalf("managed worker stopped after session cleanup: %+v (%v)", probe, err)
	}
	t.Logf("real entry/T3/Pi handshake, Probe, BackgroundWork caps, Linux scope and no-turn StartThread/EndThread verified; MCP fixture requests=%d; model turns=0", mcpCalls.Load())
}
