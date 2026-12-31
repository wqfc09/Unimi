//go:build darwin || linux

package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/contract/roles/replica"
	"github.com/wqfc09/unimi/core/core/authz"
	files "github.com/wqfc09/unimi/plugins/filesystem-files"
	"github.com/wqfc09/unimi/unimifs/sshfs"
)

// 在两台机器各启动一个进程，外部只转交一次性配对信息和阶段信号。
func TestSnapshotPairAcceptance(t *testing.T) {
	side := os.Getenv("UNIMI_PAIR_SIDE")
	if side == "" {
		t.Skip("仅双机验收")
	}
	if side != "target" && side != "source" {
		t.Fatal("未知验收端")
	}
	address := os.Getenv("UNIMI_PAIR_LISTEN")
	binary := os.Getenv("UNIMI_RESTIC_BINARY")
	if !strings.HasPrefix(address, "127.0.0.1:") || !filepath.IsAbs(binary) {
		t.Fatal("须使用回环地址和真实 restic")
	}
	root, err := os.MkdirTemp("/tmp", "ufs-pair-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	home, project := filepath.Join(root, "home"), filepath.Join(root, "project")
	for _, p := range []string{project, home} {
		if err := os.Mkdir(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	const src = "node_entry_b"
	const dst = "node_entry_a"
	const ws = "ws_remote"
	ctx, cancel := context.WithTimeout(t.Context(), 9*time.Minute)
	defer cancel()
	wait := func(path string) []byte {
		for {
			if _, err := os.Stat("abort"); err == nil {
				t.Fatal("对端提前退出")
			}
			data, e := os.ReadFile(path)
			if e == nil && len(data) > 0 {
				return data
			}
			select {
			case <-ctx.Done():
				t.Fatal("等待阶段超时", path)
			case <-time.After(150 * time.Millisecond):
			}
		}
	}
	node, route := dst, "node='node_entry_b'\nroute='reverse'"
	if side == "source" {
		node = src
		route = fmt.Sprintf("node='node_entry_a'\nroute='direct'\nurl='wss://%s/node'\nkeep_connected=true", address)
		if _, err := Join(ctx, home, node, string(wait("invite"))); err != nil {
			t.Fatal("配对失败", errs.Normalize(err).Reason)
		}
	}
	config := fmt.Sprintf("[node]\nid=%q\nprofile='minimal'\nlisten='unix'\n[plugins]\nenabled=['files','keynode','restic']\n[roles]\n'secret.backend'='keynode'\n'snapshot.store'='restic'\n[plugin.keynode]\ndirectory=%q\n[plugin.restic]\nbinary=%q\nlocation='local'\naccess='direct'\n[plugin.restic.repositories.ws_remote]\npath=%q\npassword_ref=%q\n[[peers]]\n%s\n", node, filepath.Join(root, "vault"), binary, filepath.Join(root, "repo"), remoteCheckoutSecretRef, route)
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	if err := KeynodeInitialize(ctx, home, func(KeynodeInitialization) error { return nil }); err != nil {
		t.Fatal(err)
	}
	opts := ServeOptions{}
	if side == "target" {
		opts.PeerListen = address
	}
	serviceCtx, stopService := context.WithCancel(ctx)
	defer stopService()
	ready := make(chan storageRuntime, 1)
	done := make(chan error, 1)
	go func() {
		done <- serveWithStorage(serviceCtx, home, node, project, false, opts, func(r storageRuntime) { ready <- r })
	}()
	var rt storageRuntime
	select {
	case rt = <-ready:
	case err := <-done:
		t.Fatal("启动失败", err)
	case <-time.After(10 * time.Second):
		t.Fatal("存储装配超时")
	}
	stop := func() {
		if done == nil {
			return
		}
		stopService()
		if err := <-done; err != nil {
			t.Error(err)
		}
		done = nil
	}
	defer stop()
	for deadline := time.Now().Add(6 * time.Second); ; {
		if res, err := Call(ctx, home, op.Request{Name: "hub.overview"}); err == nil && res.Err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("本地入口未就绪")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if _, err := ManageSecrets(ctx, home, "set", SecretAdminRequest{Ref: remoteCheckoutSecretRef, Value: []byte(rand.Text())}); err != nil {
		t.Fatal(err)
	}
	write := func(path string, data []byte) {
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if side == "source" {
		path := filepath.Join(project, "payload.txt")
		payload := make([]byte, 820000)
		rand.Read(payload)
		copy(payload, "historical-A")
		write(path, payload)
		register := nodeEntryRequest("workspace.register", map[string]any{"workspace": ws, "label": "Source", "kind": "plain", "node": src, "path": ".", "path_name": "project"})
		register.IdempotencyKey = "register"
		nodeEntryLocal(t, home, register)
		create := nodeEntryRequest("snapshot.create", map[string]any{"workspace": ws})
		create.IdempotencyKey = "historical"
		task := nodeEntryLocal(t, home, create)
		result := nodeEntryLocal(t, home, nodeEntryRequest("work.wait", map[string]any{"work": task.Data.(map[string]any)["work"], "timeout": 60}))
		if result.Data.(map[string]any)["state"] != "succeeded" {
			t.Fatal("快照未完成")
		}
		write(path, []byte("live-B"))
		serveSource := func() {
			f := nodeEntryFixture{b: home, principal: string(wait("principal"))}
			f.allow(t, "read")
			nodeEntryLocal(t, home, nodeEntryRequest("authz.sync_delegation.set", map[string]any{"delegate_node": dst, "operations": []string{"sync.summary", "sync.pull"}, "resources": []string{ws}, "expires_at": time.Now().Add(3 * time.Minute).UnixMilli()}))
			t.Log("已创建历史版本，当前文件已变化，只授予读取")
			wait("allow")
			f.allow(t, "read", "write")
			t.Log("已追加写入委托")
			wait("restrict")
			f.allow(t, "read")
			t.Log("缓存仅允许读取")
			wait("resume")
			f.allow(t, "read", "write")
			t.Log("恢复取件权限")
			wait("revoke")
			f.allow(t)
			t.Log("已撤销工作区委托")
			wait("finish")
			assertHistoricalPayload(t, path, []byte("live-B"))
			var fetched int
			if err := nodeEntryDB(t, home).QueryRow("SELECT count(*) FROM op_log WHERE name='snapshot.fetch' AND ended_at IS NOT NULL AND code IS NULL").Scan(&fetched); err != nil || fetched != 1 {
				t.Fatal("实际成功的来源传输次数", fetched, err)
			}
			t.Log("来源成功传输一次，同版本复用已确认")
		}
		if dir := pairDriveDirectory(t); dir != "" {
			pairFromDrive(t, ctx, rt, root, home, node, project, config, dir, stop, serveSource)
		} else {
			serveSource()
		}
		return
	}
	principal := nodeEntryLocal(t, home, op.Request{Name: "hub.overview"}).Data.(map[string]any)["principal"].(string)
	code, err := Invite(ctx, home, "storage-pair", "https://"+address+"/pair", 2*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	write("principal", []byte(principal))
	write("invite", []byte(code))
	wait("sync")
	nodeEntryLocal(t, home, nodeEntryRequest("sync.peer_resource.set", map[string]any{"peer": src, "resource_id": ws, "enabled": true}))
	local := ownerContext(principal)
	var snap host.SnapshotData
	for deadline := time.Now().Add(65 * time.Second); ; {
		item, e := rt.reader.Get(local, host.ResourceRef{Kind: "snapshot", Workspace: ws, ID: "S-0001"})
		if e == nil && json.Unmarshal(item.Data, &snap) == nil && snap.SourceRevision != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("未取得来源历史版本", e)
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Log("收到工作区投影，并经回连查询到来源固定版本")
	req := files.ReplicaPreparationRequest{Workspace: ws, Snapshot: "S-0001", Revision: *snap.SourceRevision, SourceNode: src, TargetNode: dst}
	var receipt replica.ReplicaReceipt
	prepare := func() *errs.Error {
		req.Owner = string(ids.NewThread())
		req.CheckoutID = "co_" + ulid.Make().String()
		result, _ := runHistoricalWork(t, historicalReplicaFixture{scope: scopeFixture{manager: rt.manager}}, local, "storage.replica", ws, func(ctx context.Context, w host.WorkHandle) (any, error) {
			var err error
			_, receipt, err = rt.checkout.PrepareReplicaOnStorage(ctx, req, w)
			return receipt, err
		})
		return result.Err
	}
	if e := prepare(); e == nil || e.Code != errs.PermissionDenied {
		t.Fatal("缺写授权时没有被拒绝", e)
	}
	write("denied", []byte("1"))
	wait("authorized")
	req.Revision = "wrong"
	if e := prepare(); e == nil || e.Reason != "replica_source_changed" {
		t.Fatal("错误版本未被拒绝", e)
	}
	req.Revision = *snap.SourceRevision
	var prior replica.ReplicaReceipt
	for i := 0; i < 2; i++ {
		if i == 1 {
			write("warm", []byte("1"))
			wait("restricted")
			if e := prepare(); e == nil || e.Code != errs.PermissionDenied {
				t.Fatal("已缓存的版本绕过来源委托", e)
			}
			write("refused", []byte("1"))
			wait("resumed")
		}
		if e := prepare(); e != nil {
			t.Fatal("物化失败", e)
		}
		dir, err := rt.checkout.ReplicaWorkdir(local, receipt.ReplicaID, req.Owner, receipt.BaselineID)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "payload.txt")
		data, err := os.ReadFile(path)
		if err != nil || len(data) != 820000 || !bytes.HasPrefix(data, []byte("historical-A")) {
			t.Fatal("历史文件未正确物化", err)
		}
		if i == 0 {
			prior = receipt
			write(path, []byte("private edit"))
		} else if receipt.LeaseID == prior.LeaseID || receipt.ReplicaID == prior.ReplicaID {
			t.Fatal("实例未隔离")
		}
		t.Log("已物化独立副本", i+1, len(data))
	}
	// 保留节点授权主体，实例归属来自宿主验证过的线程绑定。
	identity := authz.Identity(local)
	identity.AgentThread = req.Owner
	bound := authz.WithPrincipal(ctx, identity)
	view := ReplicaDirectory{rt.checkout, receipt.ReplicaID, receipt.BaselineID}
	reader, err := view.OpenReader(bound, "payload.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer reader.(io.Closer).Close()
	if _, err := reader.ReadAt(make([]byte, 12), 0); err != nil {
		t.Fatal(err)
	}
	identity.AgentThread = prior.Owner
	if _, err := view.Stat(authz.WithPrincipal(ctx, identity), "payload.txt"); err == nil {
		t.Fatal("其他线程越权读取")
	}
	var mount *sshfs.Handle
	point := t.TempDir()
	if *sshfsBinary != "" {
		mount = view.Mount(bound, *sshfsBinary, point)
		defer func() {
			stop, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = mount.Unmount(stop)
		}()
		start, stop := context.WithTimeout(ctx, 15*time.Second)
		defer stop()
		if err := mount.WaitReady(start); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filepath.Join(point, "payload.txt"))
		if err != nil || len(data) != 820000 || !bytes.HasPrefix(data, []byte("historical-A")) {
			t.Fatal("系统挂载读失败", err)
		}
		if err := os.WriteFile(filepath.Join(point, "forbidden"), nil, 0600); !errors.Is(err, syscall.EROFS) {
			t.Fatal("挂载未拒绝写入", err)
		}
		t.Log("系统挂载读写校验通过", mount.Status().State)
	}
	write("mounted", []byte("1"))
	wait("revoked")
	if _, err := reader.ReadAt(make([]byte, 12), 0); err == nil {
		t.Fatal("撤权后仍可读取")
	}
	if mount != nil {
		for deadline := time.Now().Add(12 * time.Second); mount.Status().State != sshfs.Failed; {
			if time.Now().After(deadline) {
				t.Fatal("挂载未退出", mount.Status())
			}
			time.Sleep(100 * time.Millisecond)
		}
		if _, err := os.Stat(filepath.Join(point, "payload.txt")); !os.IsNotExist(err) {
			t.Fatal("挂载仍在", err)
		}
		t.Log("撤权后旧句柄拒读，挂载已退出")
	}
	var n int
	if err := nodeEntryDB(t, home).QueryRow("SELECT count(*) FROM work_attempt WHERE kind='restic.backup' AND state='succeeded'").Scan(&n); err != nil || n != 1 {
		t.Fatal("目标备份次数", n, err)
	}
}
