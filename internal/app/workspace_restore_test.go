package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/contract/roles/snapshot"
	"github.com/wqfc09/unimi/plugins/storage-restic"
)

func seedRestoreRepository(t *testing.T) (string, string, []byte) {
	t.Helper()
	binary := os.Getenv("UNIMI_RESTIC_BINARY")
	if binary == "" {
		t.Skip("设置 UNIMI_RESTIC_BINARY 以验证独立仓库恢复")
	}
	ctx := context.Background()

	repo, src := t.TempDir(), t.TempDir()
	password := filepath.Join(t.TempDir(), "password")
	payload := bytes.Repeat([]byte("独立副本\n"), 6<<20)
	if err := os.WriteFile(password, []byte("temporary-test"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "文件.txt"), payload, 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init"}, {"backup", "--tag", "workspace=ws_offline,unimi=S-0001,unimi-complete=1", "."}} {
		cmd := exec.CommandContext(ctx, binary, append([]string{"--repo", repo, "--no-cache", "--password-file", password}, args...)...)
		cmd.Dir = src
		cmd.Env = []string{"HOME=" + src}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s %v", out, err)
		}
	}
	// 目标节点只登记了本机工作区，独立仓库中原机工作区的目录不可用。
	if err := os.Rename(src, filepath.Join(filepath.Dir(src), "offline")); err != nil {
		t.Fatal(err)
	}
	return binary, repo, payload
}
func TestWorkspaceRestoreIndependentRepository(t *testing.T) {
	binary, repo, payload := seedRestoreRepository(t)
	f := newScopeFixture(t)
	ctx := context.Background()
	ref := "secret://test/offline"
	store, err := restic.New(restic.Config{Binary: binary, Location: "test", Access: "direct", Repositories: map[string]restic.Repository{
		"ws_offline": {Path: repo, Access: "read", PasswordRef: ref},
	}}, snapshotRestoreSecrets{ref: []byte("temporary-test")})
	if err != nil {
		t.Fatal(err)
	}
	service, err := loadWorkspaceRestore("", f.resources, []host.Module{store}, "node_test", nil)
	if err != nil {
		t.Fatal(err)
	}
	in := restoreFileInput{Action: "list", Workspace: "ws_offline", Node: "node_test", Target: "ws_b", Directory: "副本", Path: "文件.txt"}
	run := func() (any, error) { return service.run(ctx, "node_test", in) }
	data, err := run()
	if err != nil {
		t.Fatal(err)
	}
	versions := data.(map[string]any)["versions"].([]snapshot.SnapInfo)
	if len(versions) != 1 || versions[0].Snapshot != "S-0001" {
		t.Fatalf("备份版本错误 %+v", versions)
	}
	in.Action, in.Snapshot, in.NativeID = "inspect", versions[0].Snapshot, versions[0].NativeID
	preview, err := run()
	if err != nil {
		t.Fatal(err)
	}
	size := preview.(map[string]any)["size"].(int64)
	dst := filepath.Join(f.root, "b", "副本")
	in.Action, in.Size = "restore", &size
	if _, err := run(); err == nil || errs.Normalize(err).Reason != "restore_confirmation_required" {
		t.Fatalf("缺少确认 %v", err)
	}
	in.Confirmed, in.NativeID = true, "restic:"+strings.Repeat("a", 64)
	if _, err := run(); err == nil || errs.Normalize(err).Reason != "snapshot_file_changed" {
		t.Fatalf("版本未固定 %v", err)
	}
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Fatalf("未确认或失效的恢复留下内容 %v", err)
	}
	in.NativeID = versions[0].NativeID
	if _, err := run(); err != nil {
		t.Fatal(err)
	}
	if _, err := run(); err == nil || errs.Normalize(err).Reason != "restore_directory_unavailable" {
		t.Fatalf("目标重用 %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dst, "文件.txt"))
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("副本内容与原文件不同，已读取 %d 字节 %v", len(got), err)
	}
}

func TestWorkspaceRestorePairedNode(t *testing.T) {
	binary, repo, payload := seedRestoreRepository(t)
	ctx := context.Background()
	if rclone := os.Getenv("UNIMI_RCLONE_BINARY"); rclone != "" {
		listen := pairingAddress(t)
		cfg := []byte("[localtest]\ntype = alias\nremote = " + filepath.Dir(repo) + "\n")
		serve, err := restic.StartRcloneResticServe(ctx, rclone, restic.GDriveConfig{Remote: "localtest", Root: filepath.Base(repo), Access: "append-only"}, listen, t.TempDir(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			stop, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := serve.Close(stop); err != nil {
				t.Error(err)
			}
		})
		ready, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := serve.WaitUntilHealthy(ready, 50*time.Millisecond); err != nil {
			t.Fatal(err)
		}
		repo = "rest:http://" + listen + "/"
		t.Log("通过临时 rclone 本地别名读取独立仓库")
	}
	addr := pairingAddress(t)
	f := setupNodeEntry(t, "wss://"+addr+"/node", addr)
	f.stopA()
	f.stopB()
	browser := &clientFaceFixture{home: f.a, address: pairingAddress(t)}
	f.stopA = nodeEntryService(t, f.a, "node_entry_a", filepath.Join(filepath.Dir(f.a), "a-workspace"), ServeOptions{ClientListen: browser.address, PeerRoutes: map[string]string{"node_entry_b": "wss://" + addr + "/node"}})
	config := fmt.Sprintf(`[node]
id="node_entry_b"
profile="minimal"
listen="unix"
[plugins]
enabled=["files","keynode","restic"]
[roles]
"secret.backend"="keynode"
[plugin.keynode]
directory=%q
[plugin.restic]
binary=%q
location="test"
access="direct"
[plugin.restic.repositories.ws_offline]
path=%q
access="read"
password_ref="secret://test/offline"
`, filepath.Join(filepath.Dir(f.b), "vault"), binary, repo)
	if err := os.WriteFile(filepath.Join(f.b, "config.toml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	if err := KeynodeInitialize(ctx, f.b, func(KeynodeInitialization) error { return nil }); err != nil {
		t.Fatal(err)
	}
	grant := fmt.Sprintf("[[restore]]\nnode='node_entry_a'\nprincipal=%q\nworkspace='ws_offline'\ntarget='ws_remote'\n", f.principal)
	file := filepath.Join(f.b, "restore.toml")
	if err := os.WriteFile(file, []byte(grant), 0600); err != nil {
		t.Fatal(err)
	}
	f.stopB = nodeEntryService(t, f.b, "node_entry_b", f.workspace, ServeOptions{PeerListen: addr, RestoreConfig: file})
	if _, err := ManageSecrets(ctx, f.b, "set", SecretAdminRequest{Ref: "secret://test/offline", Value: []byte("temporary-test")}); err != nil {
		t.Fatal(err)
	}
	cookie := browser.login(t)
	in := restoreFileInput{Action: "list", Workspace: "ws_offline", Node: "node_entry_b", Target: "ws_remote", Directory: "副本", Path: "文件.txt"}
	call := func() op.Result {
		t.Helper()
		raw, _ := json.Marshal(in)
		status, r, _ := browser.do(t, "POST", "/api/workspaces/restore", raw, cookie, nil)
		if status != 200 {
			t.Fatal(status, r.Err)
		}
		return r
	}
	if r := call(); r.Err == nil || r.Err.Code != errs.PermissionDenied {
		t.Fatal("未委托时可读取", r.Err)
	}
	f.allow(t, "read", "write")
	in.Workspace = "ws_other"
	if r := call(); r.Err == nil || r.Err.Reason != "restore_grant_required" {
		t.Fatal("目标写委托越过仓库授权", r.Err)
	}
	in.Workspace = "ws_offline"
	r := call()
	if r.Err != nil {
		t.Fatal("远程仓库", r.Err)
	}
	var catalog struct{ Versions []snapshot.SnapInfo }
	if !decodeWorkspaceData(r.Data, &catalog) || len(catalog.Versions) != 1 {
		t.Fatal(r)
	}
	in.Action, in.NativeID, in.Snapshot = "inspect", catalog.Versions[0].NativeID, catalog.Versions[0].Snapshot
	r = call()
	var preview struct{ Size int64 }
	if r.Err != nil || !decodeWorkspaceData(r.Data, &preview) || preview.Size != int64(len(payload)) {
		t.Fatal("远程核对", r.Err, r.Data)
	}
	in.Action, in.Size, in.Confirmed = "restore", &preview.Size, true
	f.allow(t, "read")
	if r := call(); r.Err == nil || r.Err.Code != errs.PermissionDenied {
		t.Fatal("撤销后仍能恢复", r.Err)
	}
	f.allow(t, "read", "write")
	if r := call(); r.Err != nil {
		t.Fatal("远程恢复", r.Err)
	}
	got, err := os.ReadFile(filepath.Join(f.workspace, in.Directory, in.Path))
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("远端副本内容错误 %d %v", len(got), err)
	}
}
