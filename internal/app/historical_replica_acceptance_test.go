package app

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	replicaRole "github.com/wqfc09/unimi/core/contract/roles/replica"
	snapshotrole "github.com/wqfc09/unimi/core/contract/roles/snapshot"
	"github.com/wqfc09/unimi/core/core/authz"
	coreconfig "github.com/wqfc09/unimi/core/core/config"
	"github.com/wqfc09/unimi/core/core/resource"
	"github.com/wqfc09/unimi/core/core/work"
	"github.com/wqfc09/unimi/plugins/filesystem-files"
	"github.com/wqfc09/unimi/plugins/storage-restic"
)

const (
	historicalReplicaPasswordRef = "secret://test/historical-replica"
	historicalLegacySnapshot     = "S-0099"
)

type historicalReplicaSecrets map[string][]byte

func (s historicalReplicaSecrets) Get(_ context.Context, ref string) ([]byte, error) {
	return append([]byte(nil), s[ref]...), nil
}

type historicalReplicaFixture struct {
	scope        scopeFixture
	ctx          context.Context
	workspace    resource.Workspace
	checkout     *files.CheckoutManager
	sourceStore  *restic.Store
	snapshotA    string
	snapshotB    string
	legacyNative string
	revisionA    string
	revisionB    string
	payloadA     []byte
	payloadB     []byte
}

type historicalReplicaRun struct {
	Checkout files.CheckoutRecord        `json:"checkout"`
	Baseline replicaRole.BaselineReceipt `json:"baseline"`
	Replica  replicaRole.ReplicaReceipt  `json:"replica"`
}

func TestPrepareReplica_HistoricalResticAcceptance(t *testing.T) {
	f := newHistoricalReplicaFixture(t, "")
	t.Run("trusted_S1_uses_revision_A_and_isolates_edits", func(t *testing.T) {
		testPrepareReplicaHistoricalIsolation(t, f)
	})
	t.Run("legacy_snapshot_allows_checkout_but_rejects_replica", func(t *testing.T) {
		testPrepareReplicaLegacySnapshot(t, f)
	})
}

func testPrepareReplicaHistoricalIsolation(t *testing.T, f historicalReplicaFixture) historicalReplicaRun {
	t.Helper()
	if len(f.payloadA) != len(f.payloadB) || string(f.payloadA) == string(f.payloadB) {
		t.Fatalf("fixture versions must differ while keeping the same byte length")
	}
	if f.revisionA == f.revisionB {
		t.Fatalf("equal-length source versions received the same revision: %s", f.revisionA)
	}
	ownerS2 := string(ids.NewThread())
	var checkoutS2 files.CheckoutRecord
	resultS2, _ := runHistoricalWork(t, f, ownerContext(ownerS2), "historical-s2-checkout", f.workspace.ID, func(ctx context.Context, w host.WorkHandle) (any, error) {
		var err error
		checkoutS2, err = f.checkout.Checkout(ctx, files.CheckoutRequest{ID: "co_" + ulid.Make().String(), Workspace: f.workspace.ID, Snapshot: f.snapshotB, Requester: ownerS2}, w)
		return checkoutS2, err
	})
	if resultS2.Err != nil {
		t.Fatalf("ordinary checkout of S2 failed: %+v", resultS2.Err)
	}
	assertHistoricalPayload(t, filepath.Join(checkoutS2.Path, "payload.txt"), f.payloadB)

	ownerA, ownerB := string(ids.NewThread()), string(ids.NewThread())
	preparedA := f.prepareReplica(t, ownerA, f.snapshotA)
	preparedB := f.prepareReplica(t, ownerB, f.snapshotA)
	for label, prepared := range map[string]historicalReplicaRun{"first": preparedA, "second": preparedB} {
		if prepared.Checkout.BaseSourceRevision == nil || *prepared.Checkout.BaseSourceRevision != f.revisionA {
			t.Fatalf("%s checkout did not retain S1 revision A: %+v", label, prepared.Checkout)
		}
		if prepared.Baseline.Revision != f.revisionA || prepared.Baseline.BaselineID == "" {
			t.Fatalf("%s baseline did not bind S1 revision A: %+v", label, prepared.Baseline)
		}
		if !strings.HasPrefix(prepared.Replica.ReplicaID, "rep_") || prepared.Replica.BaselineID != prepared.Baseline.BaselineID || prepared.Replica.Owner != prepared.Checkout.Requester || prepared.Replica.LeaseID == "" || prepared.Replica.State != "materialized" {
			t.Fatalf("%s Replica receipt is not bound to its checkout: %+v", label, prepared.Replica)
		}
		ctx := authz.WithPrincipal(f.ctx, authz.Principal{ID: prepared.Replica.Owner, Access: authz.Access{Owner: true}})
		if err := f.checkout.VerifyReplicaState(ctx, prepared.Replica.ReplicaID, prepared.Replica.Owner, prepared.Baseline.BaselineID, "materialized"); err != nil {
			t.Fatalf("%s provider/Core Replica lease is not active and consistent: %v", label, err)
		}
		f.assertReplicaLease(t, prepared)
	}
	if preparedA.Baseline.BaselineID != preparedB.Baseline.BaselineID || preparedA.Replica.ReplicaID == preparedB.Replica.ReplicaID {
		t.Fatalf("same source revision should share its baseline while keeping separate Replicas: A=%+v B=%+v", preparedA, preparedB)
	}

	workdirA := f.replicaWorkdir(t, preparedA)
	workdirB := f.replicaWorkdir(t, preparedB)
	assertHistoricalPayload(t, filepath.Join(workdirA, "payload.txt"), f.payloadA)
	assertHistoricalPayload(t, filepath.Join(workdirB, "payload.txt"), f.payloadA)

	edited := []byte("agent edit: " + strings.Repeat("z", len(f.payloadA)-len("agent edit: ")))
	if err := os.WriteFile(filepath.Join(workdirA, "payload.txt"), edited, 0600); err != nil {
		t.Fatal(err)
	}
	assertHistoricalPayload(t, filepath.Join(f.workspace.SourcePath, "payload.txt"), f.payloadB)
	assertHistoricalPayload(t, filepath.Join(workdirB, "payload.txt"), f.payloadA)

	// 重放同 owner 的 Coordinator 取件时应复用已有 checkout/Replica，不再恢复覆盖编辑。
	var retriedReplica []byte
	request := preparedA.Checkout.CheckoutRequest
	var retriedBaseline replicaRole.BaselineReceipt
	var retriedReceipt replicaRole.ReplicaReceipt
	result, _ := runHistoricalWork(t, f, ownerContext(ownerA), "historical-replica-retry", f.workspace.ID, func(ctx context.Context, w host.WorkHandle) (any, error) {
		var err error
		retriedBaseline, retriedReceipt, err = f.checkout.PrepareReplica(ctx, f.workspace.ID, f.snapshotA, ownerA, request.ID, w)
		if err != nil {
			return nil, err
		}
		workdir, err := f.checkout.ReplicaWorkdir(ctx, retriedReceipt.ReplicaID, retriedReceipt.Owner, retriedBaseline.BaselineID)
		if err != nil {
			return nil, err
		}
		retriedReplica, err = os.ReadFile(filepath.Join(workdir, "payload.txt"))
		return nil, err
	})
	if result.Err != nil {
		t.Fatalf("same-owner retry failed: %+v", result.Err)
	}
	if retriedBaseline.BaselineID != preparedA.Baseline.BaselineID || retriedReceipt.ReplicaID != preparedA.Replica.ReplicaID || retriedReceipt.LeaseID != preparedA.Replica.LeaseID || retriedReceipt.Owner != ownerA {
		t.Fatalf("trusted PrepareReplica retry changed the existing ID or lease: baseline=%+v replica=%+v", retriedBaseline, retriedReceipt)
	}
	assertHistoricalBytes(t, retriedReplica, edited, "same-owner retry overwrote the edited Replica")
	assertHistoricalPayload(t, filepath.Join(f.workspace.SourcePath, "payload.txt"), f.payloadB)
	assertHistoricalPayload(t, filepath.Join(workdirB, "payload.txt"), f.payloadA)

	if _, err := f.checkout.ReplicaWorkdir(ownerContext(ownerB), preparedA.Replica.ReplicaID, ownerB, preparedA.Baseline.BaselineID); err == nil {
		t.Fatal("跨实例访问了其他副本")
	}
	late := f.prepareReplica(t, string(ids.NewThread()), f.snapshotA)
	if late.Baseline.BaselineID != preparedA.Baseline.BaselineID || late.Replica.ReplicaID == preparedA.Replica.ReplicaID || late.Replica.ReplicaID == preparedB.Replica.ReplicaID {
		t.Fatal("第三实例没有复用同一基线或未隔离副本")
	}
	assertHistoricalPayload(t, filepath.Join(f.replicaWorkdir(t, late), "payload.txt"), f.payloadA)
	currentRevision, err := f.scope.resources.SourceRevision(f.ctx, f.workspace.ID)
	if err != nil || currentRevision != f.revisionB {
		t.Fatalf("Replica writes changed the live B revision: got=%q want=%q err=%v", currentRevision, f.revisionB, err)
	}
	return late
}

func testPrepareReplicaLegacySnapshot(t *testing.T, f historicalReplicaFixture) {
	t.Helper()
	if f.legacyNative == "" {
		t.Fatal("simulated legacy row is not backed by an actual restic snapshot")
	}
	owner := string(ids.NewThread())
	ownerCtx := ownerContext(owner)
	started := f.scope.call(t, ownerCtx, "workspace.checkout", files.WorkspaceCheckoutInput{Workspace: f.workspace.ID, Snapshot: historicalLegacySnapshot}, "")
	if started.Err != nil {
		t.Fatalf("legacy ordinary workspace.checkout was rejected: %+v", started.Err)
	}
	workID := started.Data.(op.WorkResult).Work
	waited := f.scope.call(t, ownerCtx, "work.wait", work.WaitInput{Work: string(workID), Timeout: 60}, "")
	if waited.Err != nil {
		t.Fatalf("legacy workspace.checkout Work did not complete: %+v", waited.Err)
	}
	workRecord, ok := waited.Data.(host.WorkRecord)
	if !ok || workRecord.State != "succeeded" {
		t.Fatalf("legacy ordinary checkout Work did not succeed: %+v", waited.Data)
	}
	var workResult op.Result
	if err := json.Unmarshal(workRecord.Result, &workResult); err != nil || workResult.Err != nil {
		t.Fatalf("legacy ordinary checkout result is unavailable: result=%+v err=%v", workResult, err)
	}
	resultBytes, err := json.Marshal(workResult.Data)
	if err != nil {
		t.Fatal(err)
	}
	var checkout files.CheckoutRecord
	if err := json.Unmarshal(resultBytes, &checkout); err != nil {
		t.Fatal(err)
	}
	if checkout.BaseSourceRevision != nil || checkout.Method != "restic_restore" || checkout.ID == "" || checkout.Requester != owner {
		t.Fatalf("legacy ordinary checkout is missing its expected untrusted evidence: %+v", checkout)
	}
	var checkoutPath string
	if err := f.scope.state.DB().QueryRow(`SELECT path FROM p_filesystem_checkout WHERE id=?`, checkout.ID).Scan(&checkoutPath); err != nil {
		t.Fatal(err)
	}
	assertHistoricalPayload(t, filepath.Join(checkoutPath, "payload.txt"), f.payloadA)

	var prepareErr error
	result, _ := runHistoricalWork(t, f, ownerCtx, "historical-legacy-replica", f.workspace.ID, func(ctx context.Context, w host.WorkHandle) (any, error) {
		_, _, prepareErr = f.checkout.PrepareReplica(ctx, f.workspace.ID, historicalLegacySnapshot, owner, checkout.ID, w)
		return nil, prepareErr
	})
	if result.Err == nil || result.Err.Reason != "replica_snapshot_revision_unbound" {
		t.Fatalf("legacy snapshot without provenance was trusted: result=%+v err=%v", result, prepareErr)
	}
	var replicas int
	if err := f.scope.state.DB().QueryRow(`SELECT count(*) FROM res_replica WHERE owner=?`, owner).Scan(&replicas); err != nil || replicas != 0 {
		t.Fatalf("rejected legacy preparation created a trusted Core Replica: count=%d err=%v", replicas, err)
	}
}

func newHistoricalReplicaFixture(t *testing.T, remote string) historicalReplicaFixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	t.Cleanup(cancel)
	scope := newScopeFixture(t)
	workspace, err := scope.resources.Workspace(ctx, "ws_a")
	if err != nil {
		t.Fatal(err)
	}
	payloadA := []byte("snapshot version A: " + strings.Repeat("a", 512) + "\n")
	payloadB := []byte("snapshot version B: " + strings.Repeat("b", 512) + "\n")
	if len(payloadA) != len(payloadB) {
		t.Fatal("historical snapshot fixture must use equal-length payloads")
	}
	payloadPath := filepath.Join(workspace.SourcePath, "payload.txt")
	if err := os.WriteFile(payloadPath, payloadA, 0600); err != nil {
		t.Fatal(err)
	}

	binary := os.Getenv("UNIMI_RESTIC_BINARY")
	if binary == "" {
		_, testFile, _, ok := runtime.Caller(0)
		if !ok {
			t.Fatal("cannot locate integration test file")
		}
		binary = filepath.Join(filepath.Dir(testFile), "../..", ".tools", "restic-v0.18.1", "restic")
		if _, err := os.Stat(binary); os.IsNotExist(err) {
			t.Skip("设置 UNIMI_RESTIC_BINARY 以验证真实历史副本")
		}
	}
	if info, err := os.Stat(binary); !filepath.IsAbs(binary) || err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		t.Fatal("UNIMI_RESTIC_BINARY 必须是可执行程序绝对路径")
	}
	repository := filepath.Join(t.TempDir(), "repository")
	secrets := historicalReplicaSecrets{historicalReplicaPasswordRef: []byte(rand.Text())}
	store, err := restic.New(restic.Config{PluginID: "restic", Binary: binary, Location: "historical-restic", Access: "direct", Repositories: map[string]restic.Repository{
		workspace.ID: {Path: repository, PasswordRef: historicalReplicaPasswordRef},
	}}, secrets)
	if err != nil {
		t.Fatal(err)
	}
	modules := []host.Module{store}
	restoreStore := store
	if remote != "" {
		backup, err := restic.New(restic.Config{PluginID: "restic-secondary", Binary: binary, Location: remoteCheckoutLocation, Access: "restore", Repositories: map[string]restic.Repository{workspace.ID: {Path: remote, Access: "append-only", PasswordRef: historicalReplicaPasswordRef}}}, secrets)
		if err != nil {
			t.Fatal(err)
		}
		result, _ := runHistoricalWork(t, historicalReplicaFixture{scope: scope}, scope.local, "isolated.init", workspace.ID, func(ctx context.Context, w host.WorkHandle) (any, error) {
			if err := store.Init(ctx, workspace.ID, nil, w); err != nil {
				return nil, err
			}
			return nil, backup.Init(ctx, workspace.ID, store, w)
		})
		if result.Err != nil {
			t.Fatal(result.Err)
		}
		modules = append(modules, backup)
		restoreStore = backup
	}
	snapshots, definitions, err := assembleSnapshots(scope.resources, modules, coreconfig.Values{})
	if err != nil {
		t.Fatal(err)
	}
	for i, m := range modules {
		if err := snapshots.ConfigurePlacement(ctx, workspace.ID, m.Manifest().ID, i); err != nil {
			t.Fatal(err)
		}
	}
	if err := scope.dispatcher.Publish("snapshots", definitions, nil); err != nil {
		t.Fatal(err)
	}
	checkoutRoot := filepath.Join(t.TempDir(), "checkouts")
	if err := os.Mkdir(checkoutRoot, 0700); err != nil {
		t.Fatal(err)
	}
	resourceReader := resource.NewReader(scope.resources, authz.LocalPolicy{})
	checkout, err := files.NewCheckoutManager(ctx, checkoutStore{state: scope.state}, restoreStore, resourceReader, files.CheckoutConfig{
		Root: checkoutRoot, SourceRoots: []string{scope.root}, Node: "node_test",
		Requester:      func(ctx context.Context) (string, error) { return authz.Identity(ctx).ID, nil },
		SourceRevision: scope.resources.SourceRevision,
	})
	if err != nil {
		t.Fatal(err)
	}
	scope.resources.BindReplicaMaterializer(checkout.Materializer())
	if err := scope.dispatcher.Publish("files", checkout.Definitions(), nil); err != nil {
		t.Fatal(err)
	}

	firstResult := createHistoricalCoreSnapshot(t, scope, ctx, workspace.ID, "historical-s1")
	snapshotA := firstResult["snapshot"].(string)
	readCtx := authz.WithPrincipal(ctx, authz.Principal{ID: "historical-fixture", Access: authz.Access{Owner: true}})
	dataA := readHistoricalSnapshotData(t, resourceReader, readCtx, workspace.ID, snapshotA)
	if dataA.SourceRevision == nil {
		t.Fatal("Core did not bind S1 to its source revision")
	}

	var legacyNative string
	if remote == "" {
		legacyInfo, legacyWork, err := pushHistoricalLegacyObject(t, scope, ctx, store, workspace)
		if err != nil {
			t.Fatal(err)
		}
		legacyOp := ids.NewOp()
		// 仅模拟这一条旧版 Core 快照登记：内容对象由真实 Restic Store.Push 创建，
		// 该行的 source_revision 留空；不改写任何正常 Core Create 生成的绑定或 trigger。
		now := time.Now().UTC().UnixMilli()
		if _, err := scope.state.DB().ExecContext(ctx, `INSERT INTO res_snapshot(id,workspace,base,reason,created_op,created_at,source_revision) VALUES(?,?,?,'manual',?,?,NULL)`, historicalLegacySnapshot, workspace.ID, snapshotA, legacyOp, now); err != nil {
			t.Fatalf("insert simulated legacy registration row: %v", err)
		}
		if _, err := scope.state.DB().ExecContext(ctx, `INSERT INTO res_snapshot_location(workspace,snapshot,location,state,native_id,work,updated_at) VALUES(?,?,?,'verified',?,?,?)`, workspace.ID, historicalLegacySnapshot, store.Location(), legacyInfo.NativeID, legacyWork, now); err != nil {
			t.Fatalf("insert simulated legacy location evidence: %v", err)
		}
		dataLegacy := readHistoricalSnapshotData(t, resourceReader, readCtx, workspace.ID, historicalLegacySnapshot)
		if dataLegacy.SourceRevision != nil {
			t.Fatalf("simulated legacy row unexpectedly has a SourceRevision: %+v", dataLegacy)
		}

		legacyNative = legacyInfo.NativeID
	}
	if err := os.WriteFile(payloadPath, payloadB, 0600); err != nil {
		t.Fatal(err)
	}
	secondResult := createHistoricalCoreSnapshot(t, scope, ctx, workspace.ID, "historical-s2")
	snapshotB := secondResult["snapshot"].(string)
	dataB := readHistoricalSnapshotData(t, resourceReader, readCtx, workspace.ID, snapshotB)
	if dataB.SourceRevision == nil || *dataB.SourceRevision == *dataA.SourceRevision {
		t.Fatalf("Core did not record the distinct S2 source revision: S1=%+v S2=%+v", dataA, dataB)
	}

	if remote != "" {
		if err := os.Rename(repository, repository+"-isolated"); err != nil {
			t.Fatal(err)
		}
	}
	return historicalReplicaFixture{
		scope: scope, ctx: ctx, workspace: workspace, checkout: checkout, sourceStore: restoreStore,
		snapshotA: snapshotA, snapshotB: snapshotB, legacyNative: legacyNative,
		revisionA: *dataA.SourceRevision, revisionB: *dataB.SourceRevision, payloadA: payloadA, payloadB: payloadB,
	}
}

func createHistoricalCoreSnapshot(t *testing.T, f scopeFixture, ctx context.Context, workspace, key string) map[string]any {
	t.Helper()
	started := f.call(t, f.local, "snapshot.create", resource.SnapshotCreateInput{Workspace: workspace}, key)
	if started.Err != nil {
		t.Fatalf("Core snapshot.create start: %+v", started.Err)
	}
	workID := started.Data.(op.WorkResult).Work
	result, err := f.manager.Wait(ctx, workID)
	if err != nil || result.Err != nil {
		t.Fatalf("Core snapshot.create Work failed: result=%+v waitErr=%v", result, err)
	}
	data, ok := result.Data.(map[string]any)
	if !ok || data["snapshot"] == nil {
		raw, _ := json.Marshal(result.Data)
		t.Fatalf("Core snapshot.create returned no registered snapshot id: %s", raw)
	}
	return data
}

func pushHistoricalLegacyObject(t *testing.T, f scopeFixture, ctx context.Context, store *restic.Store, workspace resource.Workspace) (snapshotrole.SnapInfo, ids.WorkID, error) {
	t.Helper()
	opID := ids.NewOp()
	var info snapshotrole.SnapInfo
	started := f.manager.Start(ctx, work.Spec{Op: opID, Name: "legacy.restic.push", Plugin: "restic", Principal: "historical-fixture", Workspace: workspace.ID}, func(ctx context.Context, _ any, w host.WorkHandle) (any, error) {
		var err error
		info, err = store.Push(ctx, workspace.ID, workspace.SourcePath, snapshotrole.SnapMeta{Workspace: workspace.ID, Snapshot: historicalLegacySnapshot, Kind: "plain"}, w)
		return info, err
	}, nil)
	if started.Err != nil {
		return snapshotrole.SnapInfo{}, "", started.Err
	}
	workID := started.Data.(op.WorkResult).Work
	result, err := f.manager.Wait(ctx, workID)
	if err != nil {
		return snapshotrole.SnapInfo{}, "", err
	}
	if result.Err != nil {
		return snapshotrole.SnapInfo{}, "", result.Err
	}
	return info, workID, nil
}

func (f historicalReplicaFixture) prepareReplica(t *testing.T, owner, snapshotID string) historicalReplicaRun {
	t.Helper()
	request := files.CheckoutRequest{ID: "co_" + ulid.Make().String(), Workspace: f.workspace.ID, Snapshot: snapshotID, Requester: owner}
	var prepared historicalReplicaRun
	result, _ := runHistoricalWork(t, f, ownerContext(owner), "historical-replica-prepare", f.workspace.ID, func(ctx context.Context, w host.WorkHandle) (any, error) {
		checkout, err := f.checkout.Checkout(ctx, request, w)
		if err != nil {
			return nil, err
		}
		baseline, receipt, err := f.checkout.PrepareReplica(ctx, f.workspace.ID, snapshotID, owner, request.ID, w)
		if err != nil {
			return nil, err
		}
		prepared = historicalReplicaRun{Checkout: checkout, Baseline: baseline, Replica: receipt}
		return prepared, nil
	})
	if result.Err != nil {
		t.Fatalf("trusted historical PrepareReplica failed for %s: %+v", snapshotID, result.Err)
	}
	return prepared
}

func runHistoricalWork(t *testing.T, f historicalReplicaFixture, ctx context.Context, name, workspace string, handler func(context.Context, host.WorkHandle) (any, error)) (op.Result, ids.WorkID) {
	t.Helper()
	started := f.scope.manager.Start(ctx, work.Spec{Op: ids.NewOp(), Name: name, Plugin: "coordinator", Principal: authz.Identity(ctx).ID, Workspace: workspace}, func(ctx context.Context, _ any, w host.WorkHandle) (any, error) {
		return handler(ctx, w)
	}, nil)
	if started.Err != nil {
		t.Fatalf("start Coordinator Work %s: %+v", name, started.Err)
	}
	workID := started.Data.(op.WorkResult).Work
	result, err := f.scope.manager.Wait(ctx, workID)
	if err != nil {
		t.Fatalf("wait Coordinator Work %s: %v", name, err)
	}
	return result, workID
}

func ownerContext(owner string) context.Context {
	return authz.WithPrincipal(context.Background(), authz.Principal{ID: owner, Access: authz.Access{Owner: true}})
}

func readHistoricalSnapshotData(t *testing.T, reader host.ResourceReader, ctx context.Context, workspace, id string) host.SnapshotData {
	t.Helper()
	registered, err := reader.Get(ctx, host.ResourceRef{Kind: string(ids.KindSnapshot), Workspace: workspace, ID: id})
	if err != nil {
		t.Fatalf("read Core snapshot resource %s: %v", id, err)
	}
	var data host.SnapshotData
	if err := json.Unmarshal(registered.Data, &data); err != nil {
		t.Fatalf("decode Core snapshot resource %s: %v", id, err)
	}
	return data
}

func (f historicalReplicaFixture) replicaWorkdir(t *testing.T, prepared historicalReplicaRun) string {
	t.Helper()
	ctx := authz.WithPrincipal(f.ctx, authz.Principal{ID: prepared.Replica.Owner, Access: authz.Access{Owner: true}})
	workdir, err := f.checkout.ReplicaWorkdir(ctx, prepared.Replica.ReplicaID, prepared.Replica.Owner, prepared.Baseline.BaselineID)
	if err != nil {
		t.Fatalf("resolve trusted Replica workdir: %v", err)
	}
	return workdir
}

func (f historicalReplicaFixture) assertReplicaLease(t *testing.T, prepared historicalReplicaRun) {
	t.Helper()
	var providerOwner, providerBaseline, providerLease string
	var providerExpiry int64
	if err := f.scope.state.DB().QueryRow(`SELECT owner,baseline_id,lease_id,lease_expires_at FROM p_filesystem_replica WHERE id=?`, prepared.Replica.ReplicaID).Scan(&providerOwner, &providerBaseline, &providerLease, &providerExpiry); err != nil {
		t.Fatal(err)
	}
	var coreOwner, coreBaseline, coreLeaseOwner string
	var coreLease string
	var coreExpiry int64
	if err := f.scope.state.DB().QueryRow(`SELECT r.owner,r.baseline_id,l.id,l.owner,l.expires_at FROM res_replica r JOIN res_replica_lease l ON l.replica=r.id WHERE r.id=? AND l.released_at IS NULL`, prepared.Replica.ReplicaID).Scan(&coreOwner, &coreBaseline, &coreLease, &coreLeaseOwner, &coreExpiry); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().UnixMilli()
	if providerOwner != prepared.Replica.Owner || coreOwner != providerOwner || coreLeaseOwner != providerOwner || providerBaseline != prepared.Baseline.BaselineID || coreBaseline != providerBaseline || providerLease == "" || providerLease != prepared.Replica.LeaseID || coreLease != providerLease || providerExpiry <= now || coreExpiry <= now {
		t.Fatalf("active provider/Core lease binding mismatch: provider=(%s %s %s %d) core=(%s %s %s %s %d) receipt=%+v", providerOwner, providerBaseline, providerLease, providerExpiry, coreOwner, coreBaseline, coreLease, coreLeaseOwner, coreExpiry, prepared.Replica)
	}
}

func assertHistoricalPayload(t *testing.T, path string, expected []byte) {
	t.Helper()
	actual, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	assertHistoricalBytes(t, actual, expected, "historical payload mismatch at "+path)
}

func assertHistoricalBytes(t *testing.T, actual, expected []byte, message string) {
	t.Helper()
	if string(actual) != string(expected) {
		t.Fatalf("%s: got %q want %q", message, actual, expected)
	}
}
