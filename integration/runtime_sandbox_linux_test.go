//go:build sandboxintegration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	rt "github.com/wqfc09/unimi/core/contract/roles/runtime"
	role "github.com/wqfc09/unimi/core/contract/roles/sandbox"
	runtimet3 "github.com/wqfc09/unimi/plugins/runtime-t3"
	"github.com/wqfc09/unimi/plugins/sandbox"
)

type linuxNodeReport struct {
	Samples       int  `json:"samples"`
	StartThread   int  `json:"start_thread"`
	StartTurn     int  `json:"start_turn"`
	NamespacePID  int  `json:"namespace_pid"`
	TokenRemoved  bool `json:"token_removed"`
	ControlHidden bool `json:"control_hidden"`
	CoreHidden    bool `json:"core_hidden"`
}

// 此组合使用真实 bwrap/cgroup/监督器与 Node worker，只把 T3 adapter 换成既有无 SDK 替身。
func TestLinuxSandboxNodeRuntimeReconnect(t *testing.T) {
	paths := make(map[string]string)
	for _, key := range []string{"UNIMI_NODE", "UNIMI_BRIDGE_DIR", "UNIMI_LD_SO", "UNIMI_LIB_DIR", "UNIMI_SUPERVISOR_PATH", "UNIMI_BWRAP_PATH", "UNIMI_CGROUP_PARENT"} {
		value := os.Getenv(key)
		if !filepath.IsAbs(value) {
			t.Fatalf("%s must name this run's absolute fixture path", key)
		}
		canonical, err := filepath.EvalSymlinks(value)
		if err != nil {
			t.Fatalf("canonicalize %s: %v", key, err)
		}
		paths[key] = canonical
	}
	bridge := paths["UNIMI_BRIDGE_DIR"]
	for _, name := range []string{"bridge.mjs", "transport.mjs", "worker.mjs", "test-fixture.mjs"} {
		info, err := os.Stat(filepath.Join(bridge, name))
		if err != nil || !info.Mode().IsRegular() {
			t.Fatalf("required bridge module unavailable: %s", name)
		}
	}
	root, err := os.MkdirTemp("", "unimi-node-runtime-")
	if err != nil {
		t.Fatal(err)
	}
	work, control := filepath.Join(root, "work"), filepath.Join(root, "control")
	for _, dir := range []string{work, control} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	var h role.Handle
	var coreSocket string
	stage := "create"
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		diagnostic := map[string]any{"stage": stage, "failed": t.Failed(), "stop_confirmed": false, "close_confirmed": false}
		if h.ID != "" {
			if err := sandbox.StopLinuxSupervisor(cleanup, h, 2*time.Second); err != nil {
				diagnostic["stop_error"] = err.Error()
				t.Errorf("sandbox stop unconfirmed; retained Handle at %s: %v", filepath.Join(root, "handle.json"), err)
			} else if observed, err := sandbox.InspectLinuxSupervisor(cleanup, h); err != nil || observed.Alive || len(observed.Processes) != 0 {
				diagnostic["inspect_error"] = fmt.Sprint(err)
				t.Error("sandbox did not confirm empty cgroup after Stop")
			} else {
				diagnostic["stop_confirmed"] = true
				if err := sandbox.CloseLinuxSupervisor(cleanup, h); err != nil {
					diagnostic["close_error"] = err.Error()
					t.Errorf("sandbox close unconfirmed; retained Handle at %s: %v", filepath.Join(root, "handle.json"), err)
				} else {
					removed := true
					for _, path := range []string{h.Socket, coreSocket, filepath.Join(filepath.Dir(h.Socket), "runtime-worker.sock"), filepath.Join(paths["UNIMI_CGROUP_PARENT"], "unimi-"+h.ID)} {
						for {
							if _, err := os.Stat(path); os.IsNotExist(err) {
								break
							}
							select {
							case <-cleanup.Done():
								removed = false
							case <-time.After(25 * time.Millisecond):
								continue
							}
							break
						}
					}
					if !removed {
						t.Error("Close did not confirm removal of owned sockets and cgroup")
					}
					diagnostic["close_confirmed"] = removed
				}
			}
		}
		diagnostic["failed"] = t.Failed()
		if !t.Failed() && diagnostic["close_confirmed"] == true {
			if err := os.RemoveAll(root); err != nil {
				t.Error(err)
			}
			return
		}
		data, err := json.MarshalIndent(diagnostic, "", "  ")
		if err == nil {
			err = os.WriteFile(filepath.Join(root, "diagnostic.json"), data, 0600)
		}
		if err != nil {
			t.Error(err)
		}
		t.Logf("retained this test's Handle, diagnostics and supervisor logs for reconciliation: %s", root)
	})
	readOnly := []string{paths["UNIMI_LIB_DIR"], paths["UNIMI_NODE"], bridge}
	if relative, err := filepath.Rel(paths["UNIMI_LIB_DIR"], paths["UNIMI_LD_SO"]); err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		readOnly = append(readOnly, paths["UNIMI_LD_SO"])
	}
	spec := role.Spec{View: role.View{ReadOnly: readOnly, ReadWrite: []string{work}, Workdir: work}, Network: role.NetSpec{Policy: "none"}, Limits: role.Limits{MemoryBytes: 128 << 20, Processes: 32}}
	cfg := sandbox.LinuxSupervisorConfig{HelperPath: paths["UNIMI_SUPERVISOR_PATH"], BubblewrapPath: paths["UNIMI_BWRAP_PATH"], CgroupParent: paths["UNIMI_CGROUP_PARENT"], RuntimeParent: control}
	h, err = sandbox.CreateLinuxSupervisor(ctx, cfg, spec)
	if h.ID != "" {
		data, marshalErr := json.Marshal(h)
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
	access, err := sandbox.LinuxRuntimeAccess(ctx, h)
	if err != nil || access.State.WorkerReady {
		t.Fatal("supervisor must initially expose an unpaired runtime endpoint")
	}
	coreSocket = access.CoreSocket
	stage = "start"
	argv := []string{paths["UNIMI_LD_SO"], "--library-path", paths["UNIMI_LIB_DIR"], paths["UNIMI_NODE"], "--input-type=module", "-e", linuxNodeWorkerScript}
	leader, err := sandbox.StartLinuxSupervisor(ctx, h, argv, map[string]string{"UNIMI_TEST_BRIDGE": bridge, "UNIMI_TEST_WORK": work, "UNIMI_TEST_CONTROL": h.Socket, "UNIMI_TEST_CORE": access.CoreSocket})
	if err != nil || leader.PID <= 0 {
		t.Fatal("sandbox Node worker did not start", err)
	}
	attach := func() *runtimet3.Client {
		t.Helper()
		for {
			current, err := sandbox.LinuxRuntimeAccess(ctx, h)
			if err != nil {
				t.Fatal(err)
			}
			if current.CoreSocket != access.CoreSocket || current.Token != access.Token {
				t.Fatal("supervisor runtime identity changed during Core reattachment")
			}
			if current.State.WorkerReady {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatal("broker did not publish an authenticated WorkerReady")
			case <-time.After(25 * time.Millisecond):
			}
		}
		conn, err := (&net.Dialer{}).DialContext(ctx, "unix", access.CoreSocket)
		if err != nil {
			t.Fatal(err)
		}
		client, err := runtimet3.New(ctx, conn, access.Token)
		if err != nil {
			t.Fatal(err)
		}
		return client
	}
	readReport := func(after int) linuxNodeReport {
		t.Helper()
		for {
			data, err := os.ReadFile(filepath.Join(work, "report.json"))
			if err == nil {
				var report linuxNodeReport
				if err := json.Unmarshal(data, &report); err != nil {
					t.Fatal("invalid atomic worker report", err)
				}
				if report.StartThread == 1 && report.StartTurn == 1 && report.Samples > after {
					if report.NamespacePID <= 0 || !report.TokenRemoved || !report.ControlHidden || !report.CoreHidden {
						t.Fatal("worker report did not prove isolated control paths and cleared token")
					}
					return report
				}
			} else if !os.IsNotExist(err) {
				t.Fatal(err)
			}
			select {
			case <-ctx.Done():
				t.Fatal("worker report did not confirm one thread/turn start")
			case <-time.After(25 * time.Millisecond):
			}
		}
	}
	stage = "first_core"
	first := attach()
	defer first.Close()
	ref, err := first.StartThread(ctx, rt.ThreadSpec{Identity: "agt_linux_node_fixture", Workdir: work, Model: rt.ModelRef{Route: "fixture"}, Policy: rt.RuntimePolicy{Mode: "test-only", Sandbox: "bwrap"}})
	if err != nil {
		t.Fatal(err)
	}
	turn, err := first.StartTurn(ctx, ref, rt.TurnInput{Message: rt.Message{Role: "user", Text: "synthetic Linux fixture"}})
	if err != nil {
		t.Fatal(err)
	}
	before := readReport(0)
	observed, err := sandbox.InspectLinuxSupervisor(ctx, h)
	if err != nil || !observed.Alive || len(observed.Processes) == 0 {
		t.Fatal("supervisor did not confirm a live worker cgroup")
	}
	// 将 Node 自报 namespace PID 与专属 cgroup 的宿主进程记录对应，避免仅凭脚本字段宣称 PID 隔离。
	hostPID := 0
	for _, proc := range observed.Processes {
		data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", proc.PID))
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(data), "\n") {
			fields := strings.Fields(line)
			if len(fields) >= 3 && fields[0] == "NSpid:" {
				pid, err := strconv.Atoi(fields[len(fields)-1])
				if err == nil && pid == before.NamespacePID {
					hostPID = proc.PID
				}
			}
		}
	}
	if hostPID == 0 {
		t.Fatal("Node PID was not found in a nested PID namespace inside the owned cgroup")
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	stage = "reattach_core"
	second := attach()
	defer second.Close()
	resumed, err := second.ResumeThread(ctx, ref)
	if err != nil || resumed != ref {
		t.Fatal("reattached runtime did not retain the same ThreadRef", err)
	}
	state, err := second.Inspect(ctx, ref)
	if err != nil || !state.Alive || state.State != "running" || state.Turn == nil || *state.Turn != turn {
		t.Fatal("reattached runtime did not retain the same active TurnRef", err)
	}
	after := readReport(before.Samples)
	if after.NamespacePID != before.NamespacePID {
		t.Fatal("Node namespace PID changed across Core reconnect")
	}
	observed, err = sandbox.InspectLinuxSupervisor(ctx, h)
	if err != nil || !observed.Alive {
		t.Fatal("supervisor worker exited during Core reconnect")
	}
	retained := false
	for _, proc := range observed.Processes {
		retained = retained || proc.PID == hostPID
	}
	if !retained {
		t.Fatal("Node host PID changed across Core reconnect")
	}
	stage = "verified"
	t.Logf("real Linux bwrap/Node/extproto reconnect verified; worker report: %+v; SDK/model/tool calls=0", after)
}

const linuxNodeWorkerScript = `
import {pathToFileURL} from 'node:url';
const base=process.env.UNIMI_TEST_BRIDGE;
const {consumeRuntimeEnvironment,connectSupervisedWorker}=await import(pathToFileURL(base+'/worker.mjs'));
const connection=consumeRuntimeEnvironment();
const {fixtureBridge}=await import(pathToFileURL(base+'/test-fixture.mjs'));
const {statSync,writeFileSync,renameSync}=await import('node:fs');
if(process.version!=='v26.12.1') throw new Error('Pinned Node version required');
const hidden=(path)=>{try{statSync(path);return false;}catch(error){if(error.code==='ENOENT'||error.code==='EACCES')return true;throw error;}};
const fixture=fixtureBridge();
const factory={...fixture.bridge.factory,caps:fixture.bridge.info.caps};
let samples=0;
const report=()=>{
 const value={samples:++samples,start_thread:fixture.calls.filter(c=>c.method==='ensureThread').length,start_turn:fixture.calls.filter(c=>c.method==='startTurn').length,namespace_pid:process.pid,token_removed:!('UNIMI_RUNTIME_TOKEN' in process.env),control_hidden:hidden(process.env.UNIMI_TEST_CONTROL),core_hidden:hidden(process.env.UNIMI_TEST_CORE)};
 const path=process.env.UNIMI_TEST_WORK+'/report.json';
 writeFileSync(path+'.tmp',JSON.stringify(value),{mode:0o600});renameSync(path+'.tmp',path);
};
report();setInterval(report,25);
await connectSupervisedWorker({...connection,factory});
`
