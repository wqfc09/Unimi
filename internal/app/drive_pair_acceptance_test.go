//go:build darwin || linux

package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/resource/peer"
	"github.com/wqfc09/unimi/plugins/storage-restic"
)

// 仅 Mac 来源节点在其隔离 Keynode 内登记授权。目标节点无 Google 凭据。
func pairFromDrive(t *testing.T, ctx context.Context, rt storageRuntime, root, home, node, project, config, dir string, stop, serveSource func()) {
	t.Helper()
	const ws = "ws_remote"
	const desktop = "secret://drive/desktop"
	const refresh = "secret://drive/refresh"
	client, key, token := readDriveLogin(t, dir)
	defer clear(key)
	for ref, value := range map[string][]byte{desktop: key, refresh: token} {
		_, err := ManageSecrets(ctx, home, "set", SecretAdminRequest{Ref: ref, Value: value})
		clear(value)
		if err != nil {
			t.Fatal("隔离 Keynode 写入失败", err)
		}
	}
	principal := nodeEntryLocal(t, home, op.Request{Name: "hub.overview"}).Data.(map[string]any)["principal"].(string)
	grants, err := peer.NewSecretGrant(node, principal, []string{desktop, refresh})
	if err != nil {
		t.Fatal(err)
	}
	thread := string(ids.NewThread())
	permit := drivePermit{grants: grants, thread: thread, workspace: ws, folder: os.Getenv("UNIMI_ACCEPTANCE_DRIVE_FOLDER"), client: client, desktopRef: desktop, refreshRef: refresh, until: time.Now().Add(8 * time.Minute)}
	identity := authz.Identity(ownerContext(principal))
	identity.AgentThread = thread
	bound := authz.WithPrincipal(ctx, identity)
	expectedReads := 4
	if os.Getenv("UNIMI_N5_DRIVE") == "1" {
		folder, cleanup := newN5Folder(t, bound, rt.drive, permit)
		defer cleanup()
		permit.folder = folder
		expectedReads += 2
	}
	binary := os.Getenv("UNIMI_RCLONE_BINARY")
	listen := unusedLoopbackAddress(t)
	denied := func(ctx context.Context, p drivePermit, workspace string) {
		err := rt.drive.withRepository(ctx, p, workspace, binary, listen, root, func(context.Context, string) error { t.Fatal("意外取得云仓库"); return nil })
		if err == nil || errs.Normalize(err).Code != errs.PermissionDenied {
			t.Fatal("未按范围拒绝", err)
		}
	}
	denied(ownerContext(principal), permit, ws)
	denied(bound, permit, "ws_elsewhere")
	expired := permit
	expired.until = time.Now().Add(-time.Second)
	denied(bound, expired, ws)
	t.Log("Keynode 受限授权已拒绝错误线程、工作区及过期任务")
	err = rt.drive.withRepository(bound, permit, ws, binary, listen, root, func(ctx context.Context, repo string) error {
		target, err := restic.New(restic.Config{Binary: os.Getenv("UNIMI_RESTIC_BINARY"), Location: "drive", Access: "restore", Repositories: map[string]restic.Repository{ws: {Path: repo, PasswordRef: remoteCheckoutSecretRef, Access: "append-only"}}}, rt.drive.secrets)
		if err != nil {
			return err
		}
		defer target.Close(ctx)
		result, _ := runHistoricalWork(t, historicalReplicaFixture{scope: scopeFixture{manager: rt.manager}}, ctx, "storage.copy", ws, func(ctx context.Context, w host.WorkHandle) (any, error) {
			if err := target.Init(ctx, ws, rt.wire.store, w); err != nil {
				return nil, err
			}
			return target.CopyFrom(ctx, ws, "S-0001", rt.wire.store, w)
		})
		if result.Err != nil {
			return result.Err
		}
		check, err := target.Verify(ctx, ws, "S-0001")
		if err != nil {
			return err
		}
		if !check.OK {
			t.Fatal("Drive 数据包校验失败")
		}
		return nil
	})
	if err != nil {
		t.Fatal("云端复制失败", err)
	}
	t.Log("云端完整校验通过，首个存储进程已关闭")
	if err := os.Rename(filepath.Join(root, "repo"), filepath.Join(root, "offline")); err != nil {
		t.Fatal(err)
	}
	err = rt.drive.withRepository(bound, permit, ws, binary, listen, root, func(_ context.Context, repo string) error {
		var reads int
		if err := rt.drive.db.QueryRow("SELECT count(*) FROM audit WHERE action IN ('secret.drive.desktop','secret.drive.refresh') AND decision='allowed'").Scan(&reads); err != nil || reads != expectedReads {
			t.Fatal("取秘审计缺失", reads, err)
		}
		stop()
		restore := strings.Replace(config, filepath.Join(root, "repo"), repo, 1)
		restore = strings.Replace(restore, "access='direct'", "access='restore'", 1)
		restore = strings.Replace(restore, "[plugin.restic.repositories.ws_remote]", "[plugin.restic.repositories.ws_remote]\naccess='read'", 1)
		if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(restore), 0600); err != nil {
			return err
		}
		closeRestore := nodeEntryService(t, home, node, project, ServeOptions{})
		defer closeRestore()
		if _, err := os.Stat(filepath.Join(root, "repo")); !os.IsNotExist(err) {
			t.Fatal("本地仓库仍可用")
		}
		t.Log("第二次自动刷新通过，来源节点仅能从 Drive 恢复")
		serveSource()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
