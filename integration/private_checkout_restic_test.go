package integration

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/roles/snapshot"
	"github.com/wqfc09/unimi/plugins/filesystem-files"
	"github.com/wqfc09/unimi/plugins/storage-restic"
)

// 验证真实恢复出的私有副本及其登记；资源与秘密使用隔离测试数据。
func TestPrivateCheckoutRealRestic(t *testing.T) {
	binary := os.Getenv("UNIMI_RESTIC_BINARY")
	if binary == "" {
		t.Skip("设置 UNIMI_RESTIC_BINARY 以验证私有取件的真实恢复")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	source, private := t.TempDir(), filepath.Join(t.TempDir(), "private")
	if err := os.Mkdir(private, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "payload.txt"), []byte("original snapshot\n"), 0600); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "checkout.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	snapshots, err := restic.New(restic.Config{Binary: binary, Location: "private-copy", Access: "direct", Repositories: map[string]restic.Repository{
		"ws_fixture": {Path: filepath.Join(t.TempDir(), "repository"), PasswordRef: "secret://fixture/checkout"},
	}}, checkoutFixtureSecrets{})
	if err != nil {
		t.Fatal(err)
	}
	work := &completionWork{id: ids.NewWork()}
	if _, err := snapshots.Push(ctx, "ws_fixture", source, snapshot.SnapMeta{Snapshot: "S-0001", Workspace: "ws_fixture", Kind: "plain"}, work); err != nil {
		t.Fatal(err)
	}
	cfg := files.CheckoutConfig{Root: private, SourceRoots: []string{source}}
	manager, err := files.NewCheckoutManager(ctx, completionStore{db}, snapshots, checkoutFixtureReader{}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	request := files.CheckoutRequest{ID: "co_" + ulid.Make().String(), Workspace: "ws_fixture", Snapshot: "S-0001", Requester: string(ids.NewThread())}
	result, err := manager.Checkout(ctx, request, work)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := os.ReadFile(filepath.Join(result.Path, "payload.txt"))
	if err != nil || string(payload) != "original snapshot\n" {
		t.Fatalf("真实副本内容：%q %v", payload, err)
	}
	if err := os.WriteFile(filepath.Join(result.Path, "payload.txt"), []byte("agent edit\n"), 0600); err != nil {
		t.Fatal(err)
	}
	manager, err = files.NewCheckoutManager(ctx, completionStore{db}, snapshots, checkoutFixtureReader{}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	previousAttempts := len(work.attempts)
	if _, err := manager.Checkout(ctx, request, work); err != nil || len(work.attempts) != previousAttempts {
		t.Fatalf("重建管理器后未复用原副本：%v", err)
	}
	if err := manager.Release(ctx, request); err != nil {
		t.Fatal(err)
	}
	payload, err = os.ReadFile(filepath.Join(result.Path, "payload.txt"))
	if err != nil || string(payload) != "agent edit\n" {
		t.Fatalf("释放后未保留工作副本：%q %v", payload, err)
	}
	payload, err = os.ReadFile(filepath.Join(source, "payload.txt"))
	if err != nil || string(payload) != "original snapshot\n" {
		t.Fatalf("用户源目录被改变：%q %v", payload, err)
	}
	var released int64
	if err := db.QueryRow(`SELECT released_at FROM p_filesystem_checkout WHERE id=? AND method='restic_restore'`, request.ID).Scan(&released); err != nil || released == 0 {
		t.Fatalf("释放登记未保存：%d %v", released, err)
	}
}

type checkoutFixtureSecrets struct{}

func (checkoutFixtureSecrets) Get(_ context.Context, ref string) ([]byte, error) {
	if ref != "secret://fixture/checkout" {
		return nil, fmt.Errorf("unexpected secret reference: %s", ref)
	}
	return []byte("isolated-restic-test-only"), nil
}

type checkoutFixtureReader struct{ host.ResourceReader }

func (checkoutFixtureReader) Get(_ context.Context, ref host.ResourceRef) (host.Resource, error) {
	var data any
	switch {
	case ref.Kind == "workspace" && ref.ID == "ws_fixture":
		data = host.WorkspaceData{State: "active"}
	case ref.Kind == "snapshot" && ref.ID == "S-0001" && ref.Workspace == "ws_fixture":
		data = host.SnapshotData{Workspace: "ws_fixture"}
	default:
		return host.Resource{}, fmt.Errorf("unexpected resource: %+v", ref)
	}
	raw, err := json.Marshal(data)
	return host.Resource{Data: raw}, err
}
