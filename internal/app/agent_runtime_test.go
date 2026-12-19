package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	envrole "github.com/wqfc09/unimi/core/contract/roles/agentenv"
	"github.com/wqfc09/unimi/core/contract/roles/model"
	runtimerole "github.com/wqfc09/unimi/core/contract/roles/runtime"
	sandboxrole "github.com/wqfc09/unimi/core/contract/roles/sandbox"
	"github.com/wqfc09/unimi/core/contract/roles/snapshot"
	"github.com/wqfc09/unimi/core/core/store"
	"github.com/wqfc09/unimi/core/core/work"
	agentplugin "github.com/wqfc09/unimi/plugins/agent"
	"github.com/wqfc09/unimi/plugins/filesystem-files"
	agentenv "github.com/wqfc09/unimi/plugins/runtime-agent-env"
	"github.com/wqfc09/unimi/plugins/sandbox"
)

func TestAgentRuntimeSelectsPersistedOriginalHandle(t *testing.T) {
	record, binding, preparation, handle := agentRuntimeReceiptFixture(t)
	record.Attempts = append([]host.AttemptRecord{{Kind: "filesystem.checkout.restore", State: "succeeded"}}, record.Attempts...)
	gotPreparation, gotHandle, err := agentSandboxReceipt(record, binding)
	if err != nil || gotPreparation != preparation || gotHandle != handle {
		t.Fatalf("persistent handle selection: %+v %+v %v", gotPreparation, gotHandle, err)
	}
}

func TestAgentRuntimeRejectsForeignOrUnconfirmedReceipts(t *testing.T) {
	for _, scenario := range []string{"unknown", "missing_handle", "different_checkout", "different_work", "different_node", "duplicate_create"} {
		t.Run(scenario, func(t *testing.T) {
			record, binding, _, _ := agentRuntimeReceiptFixture(t)
			switch scenario {
			case "unknown":
				record.Attempts[0].State = "unknown"
			case "missing_handle":
				record.Attempts[0].Result = []byte(`{"data":{}}`)
			case "different_checkout":
				binding.Checkout = "co_another"
			case "different_work":
				binding.StartWork = string(ids.NewWork())
			case "different_node":
				binding.Node = "node_another"
			case "duplicate_create":
				record.Attempts = append(record.Attempts, record.Attempts[0])
			}
			if _, _, err := agentSandboxReceipt(record, binding); errs.Normalize(err) == nil || errs.Normalize(err).Code != errs.UnknownOutcome {
				t.Fatalf("foreign or unconfirmed receipt accepted: %v", err)
			}
		})
	}
}

func TestReplicaBindingOwnerMismatchIsNotCleanupCapability(t *testing.T) {
	binding, ok := replicaCleanupBinding(files.ReplicaBinding{ReplicaID: "rep_foreign", BaselineID: "base_foreign", Owner: "thr_alice", LeaseID: "ls_foreign"}, "thr_bob")
	if ok || binding.ID != "" {
		t.Fatalf("foreign Replica binding became cleanup capability: %+v ok=%v", binding, ok)
	}
}

func TestAgentRuntimeUsesPrivateViewsAndExactEndpointPorts(t *testing.T) {
	root := t.TempDir()
	config, session, workdir, packageRoot := filepath.Join(root, "config"), filepath.Join(root, "session"), filepath.Join(root, "checkout"), filepath.Join(root, "package")
	for _, path := range []string{config, session, workdir, packageRoot} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(session, "home"), 0700); err != nil {
		t.Fatal(err)
	}
	a := &agentExecution{config: agentExecutionConfig{Path: packageRoot + "/bin", ReadOnly: []string{packageRoot}}}
	view, launch, err := a.launchView(workdir, envrole.EnvSpec{
		Home: filepath.Join(session, "home"),
		Paths: []envrole.PathSpec{
			{Path: config, Mode: envrole.PathReadWrite},
			{Path: session, Mode: envrole.PathReadWrite},
			{Path: filepath.Join(session, "home"), Mode: envrole.PathReadWrite},
		},
		Driver: envrole.DriverConfig{Env: map[string]string{"UNIMI_MODEL_API_KEY": "fixture-secret"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(view.ReadOnly, []string{packageRoot}) || !reflect.DeepEqual(view.ReadWrite, []string{workdir, config, session, filepath.Join(session, "home")}) || launch["HOME"] != filepath.Join(session, "home") || launch["UNIMI_MODEL_API_KEY"] != "fixture-secret" || launch["PATH"] != a.config.Path {
		t.Fatalf("private view or anonymous launch binding: %+v", view)
	}
	if info, err := os.Stat(launch["HOME"]); err != nil || info.Mode().Perm() != 0700 {
		t.Fatalf("private Home mode: %v %v", info, err)
	}
	network, err := agentNetwork(runtimerole.ThreadSpec{Model: runtimerole.ModelRef{BaseURL: "http://127.0.0.1:9100/v1", Token: "fixture-secret"}, MCP: []runtimerole.MCPServer{{URL: "http://[::1]:9200/mcp", Headers: map[string]string{"Authorization": "Bearer fixture-secret"}}}})
	if err != nil || network.Policy != "public_no_lan" || !reflect.DeepEqual(network.Allow, []string{"127.0.0.1:9100", "[::1]:9200"}) {
		t.Fatalf("precise endpoint exception: %+v %v", network, err)
	}
	encoded, err := json.Marshal(network)
	if err != nil || strings.Contains(string(encoded), "fixture-secret") {
		t.Fatal("network plan included temporary token")
	}
	if _, err := agentNetwork(runtimerole.ThreadSpec{Model: runtimerole.ModelRef{BaseURL: "http://192.168.1.8:9100/v1"}}); errs.Normalize(err) == nil || errs.Normalize(err).Reason != "agent_endpoint_not_loopback" {
		t.Fatalf("unexpected LAN exception: %v", err)
	}
}

func TestAgentRuntimeCleanupRetriesAfterStopAndRevokeFailure(t *testing.T) {
	ctx := context.Background()
	state, err := store.Open(ctx, filepath.Join(t.TempDir(), "cleanup.db"), "node_fixture")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { state.Close() })
	record, binding, preparation, handle := agentRuntimeReceiptFixture(t)
	preparation.Checkout = "co_" + strings.TrimPrefix(string(ids.NewThread()), "thr_")
	binding.Checkout = preparation.Checkout
	binding.Runtime = runtimerole.ThreadRef{Instance: "runtime-t3", ID: "thread-fixture", NativeID: "pi:fixture"}
	control, err := os.MkdirTemp("/tmp", "ac-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(control) })
	handle.Socket = filepath.Join(control, "control.sock")
	listener, err := net.Listen("unix", handle.Socket)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(handle.Socket, 0600); err != nil {
		t.Fatal(err)
	}
	var stops, closes atomic.Int32
	var failInspect atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_ = conn.SetDeadline(time.Now().Add(time.Second))
			var request struct{ Op string }
			if err := json.NewDecoder(conn).Decode(&request); err == nil {
				response := map[string]any{"handle": handle, "observed": sandboxrole.Observed{Alive: false}}
				switch request.Op {
				case "inspect":
					if failInspect.Load() {
						response["error"], response["code"] = "fixture inspect unavailable", errs.Unavailable
					}
				case "stop":
					stops.Add(1)
				case "close":
					closes.Add(1)
				default:
					t.Error("stopped tree requested a runtime connection:", request.Op)
					response["error"], response["code"] = "unexpected runtime access", errs.Unavailable
				}
				_ = json.NewEncoder(conn).Encode(response)
			}
			_ = conn.Close()
		}
	}()
	t.Cleanup(func() { listener.Close(); <-done })
	intent, err := json.Marshal(preparation)
	if err != nil {
		t.Fatal(err)
	}
	result, err := json.Marshal(op.Result{Op: record.Op, Data: handle})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := state.DB().Exec(`INSERT INTO work(id,op,name,plugin,workspace,config_version,state,created_at,updated_at) VALUES(?,?,'agent.thread.start','agent',?,1,'running',1,1)`, record.ID, record.Op, record.Workspace); err != nil {
		t.Fatal(err)
	}
	if _, err := state.DB().Exec(`INSERT INTO work_attempt(id,work,ordinal,kind,intent,state,result) VALUES(?,?,1,'agent.sandbox.create',?,'succeeded',?)`, ids.NewAttempt(), record.ID, string(intent), string(result)); err != nil {
		t.Fatal(err)
	}
	checkoutRoot := t.TempDir()
	if err := os.Chmod(checkoutRoot, 0700); err != nil {
		t.Fatal(err)
	}
	checkout, err := files.NewCheckoutManager(ctx, agentCleanupStore{state}, agentCleanupSnapshots{}, agentCleanupResources{}, files.CheckoutConfig{Root: checkoutRoot, SourceRoots: []string{t.TempDir()}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := state.DB().Exec(`INSERT INTO p_filesystem_checkout(id,workspace,snapshot,requester,method,location,freshness,path,created_at) VALUES(?,?,?,?,'restic_restore','fixture','available',?,1)`, binding.Checkout, binding.Workspace, preparation.Snapshot, binding.Thread, filepath.Join(checkoutRoot, binding.Checkout)); err != nil {
		t.Fatal(err)
	}
	endpoint := &agentCleanupEndpoints{}
	environment, err := agentenv.New(agentenv.Config{EnvVersion: "fixture", DefaultRoute: agentenv.DefaultRoute(), Protocol: "openai.chat", RunRoot: filepath.Join(t.TempDir(), "runs"), SessionRoot: filepath.Join(t.TempDir(), "sessions"), IssueMCP: func(context.Context, agentenv.MCPRequest) (agentenv.MCPGrant, error) {
		return agentenv.MCPGrant{}, errors.New("unexpected issuance")
	}, RevokeMCP: func(context.Context, string) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	if err := environment.Provision(ctx, agentCleanupHost{endpoint: endpoint}); err != nil {
		t.Fatal(err)
	}
	a := &agentExecution{config: agentExecutionConfig{Node: binding.Node, Instance: binding.Instance}, checkout: checkout, env: environment, backend: sandbox.NewLinuxBackend(sandbox.LinuxSupervisorConfig{}), works: work.New(state), clients: map[string]agentConnection{}}
	if err := a.CompletionCleanup(ctx, binding, agentCleanupWork{}); errs.Normalize(err) == nil || errs.Normalize(err).Code != errs.UnknownOutcome || stops.Load() != 1 || closes.Load() != 0 || endpoint.revokes != 1 {
		t.Fatalf("first stop/revoke failure: stops=%d closes=%d revokes=%d err=%v", stops.Load(), closes.Load(), endpoint.revokes, err)
	}
	failInspect.Store(true)
	if err := a.CompletionCleanup(ctx, binding, agentCleanupWork{}); errs.Normalize(err) == nil || errs.Normalize(err).Code != errs.UnknownOutcome || endpoint.revokes != 1 {
		t.Fatalf("unavailable observation proceeded with release: %v", err)
	}
	failInspect.Store(false)
	if err := a.CompletionCleanup(ctx, binding, agentCleanupWork{}); err != nil || stops.Load() != 2 || closes.Load() != 1 || endpoint.revokes != 2 {
		t.Fatalf("stopped tree could not continue release: stops=%d closes=%d revokes=%d err=%v", stops.Load(), closes.Load(), endpoint.revokes, err)
	}
	var released sql.NullInt64
	if err := state.DB().QueryRow(`SELECT released_at FROM p_filesystem_checkout WHERE id=?`, binding.Checkout).Scan(&released); err != nil || !released.Valid {
		t.Fatalf("checkout release not recorded: %+v %v", released, err)
	}
}

func TestAgentRuntimeEndsAfterActiveTurnIsObservedTerminal(t *testing.T) {
	ref := runtimerole.ThreadRef{Instance: "runtime-t3", ID: "fixture", NativeID: "pi:fixture"}
	r := &agentEndingRuntime{ref: ref}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := endAgentRuntime(ctx, r, ref); err != nil {
		t.Fatal(err)
	}
	want := []string{"inspect-active", "interrupt", "inspect-active", "inspect-terminal", "end", "inspect-ended"}
	if !reflect.DeepEqual(r.calls, want) {
		t.Fatalf("EndThread ran before observing terminal: %v", r.calls)
	}
}

type agentEndingRuntime struct {
	runtimerole.Runtime
	ref      runtimerole.ThreadRef
	calls    []string
	observed int
	ended    bool
}

func (r *agentEndingRuntime) Inspect(context.Context, runtimerole.ThreadRef) (runtimerole.Observed, error) {
	if r.ended {
		r.calls = append(r.calls, "inspect-ended")
		return runtimerole.Observed{State: "ended"}, nil
	}
	r.observed++
	if r.observed < 3 {
		r.calls = append(r.calls, "inspect-active")
		return runtimerole.Observed{Alive: true, State: "running", Turn: &runtimerole.TurnRef{Thread: r.ref, ID: "active", NativeID: "pi:active"}}, nil
	}
	r.calls = append(r.calls, "inspect-terminal")
	return runtimerole.Observed{Alive: true, State: "idle"}, nil
}

func (r *agentEndingRuntime) InterruptTurn(context.Context, runtimerole.TurnRef) error {
	r.calls = append(r.calls, "interrupt")
	return nil
}

func (r *agentEndingRuntime) EndThread(context.Context, runtimerole.ThreadRef) error {
	r.calls = append(r.calls, "end")
	r.ended = true
	return nil
}

type agentCleanupStore struct{ state *store.Store }

func (s agentCleanupStore) DB() *sql.DB { return s.state.DB() }
func (s agentCleanupStore) Tx(ctx context.Context, fn func(host.Tx) error) error {
	return s.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error { return fn(agentCleanupTx{tx}) })
}

type agentCleanupTx struct{ *sql.Tx }

func (agentCleanupTx) Emit(context.Context, event.Event) error { return errors.New("unexpected emit") }

type agentCleanupSnapshots struct{ snapshot.Store }

func (agentCleanupSnapshots) Location() string { return "fixture" }

type agentCleanupResources struct{ host.ResourceReader }
type agentCleanupEndpoints struct {
	model.Endpoints
	revokes int
}

func (e *agentCleanupEndpoints) Revoke(context.Context, string) error {
	e.revokes++
	if e.revokes == 1 {
		return errors.New("fixture revoke temporarily unavailable")
	}
	return nil
}

type agentCleanupHost struct {
	host.Host
	endpoint model.Endpoints
}

func (h agentCleanupHost) Role(name string) (any, error) {
	if name == model.Role {
		return h.endpoint, nil
	}
	return &sandbox.Backend{}, nil
}
func (agentCleanupHost) ProvideRole(string, any) error { return nil }

type agentCleanupWork struct{ host.WorkHandle }

func (agentCleanupWork) Intent(string, any) (host.AttemptID, error) { return "att_fixture", nil }
func (agentCleanupWork) Outcome(host.AttemptID, any, error) error   { return nil }

func agentRuntimeReceiptFixture(t *testing.T) (host.WorkRecord, agentplugin.CompletionBinding, agentplugin.ThreadPreparation, sandboxrole.Handle) {
	t.Helper()
	workID := ids.NewWork()
	preparation := agentplugin.ThreadPreparation{Thread: string(ids.NewThread()), Identity: "agt_fixture", Instance: "rti_pi", Node: "node_fixture", Workspace: "ws_fixture", Snapshot: "S-0001", Checkout: "co_fixed", Sandbox: "sbx_fixed", CreatorRef: string(ids.NewSession()), Mode: "supervised", Model: agentenv.DefaultRoute(), StartWork: string(workID)}
	intent, err := json.Marshal(preparation)
	if err != nil {
		t.Fatal(err)
	}
	handle := sandboxrole.Handle{ID: "0123456789abcdef0123456789abcdef", PID: 123, Socket: "/private/fixture/control.sock"}
	operation := ids.NewOp()
	result, err := json.Marshal(op.Result{Op: operation, Data: handle})
	if err != nil {
		t.Fatal(err)
	}
	record := host.WorkRecord{ID: workID, Op: operation, Name: "agent.thread.start", Plugin: "agent", Workspace: preparation.Workspace, Attempts: []host.AttemptRecord{{Work: workID, Kind: "agent.sandbox.create", State: "succeeded", Intent: intent, Result: result}}}
	binding := agentplugin.CompletionBinding{Thread: preparation.Thread, Identity: preparation.Identity, Instance: preparation.Instance, Node: preparation.Node, Workspace: preparation.Workspace, Checkout: preparation.Checkout, Sandbox: preparation.Sandbox, StartWork: preparation.StartWork, CreatorRef: preparation.CreatorRef}
	return record, binding, preparation, handle
}
