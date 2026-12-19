package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestSnapshotEntryRealResticFirstCreate(t *testing.T) {
	binary := os.Getenv("UNIMI_RESTIC_BINARY")
	if binary == "" {
		t.Skip("设置UNIMI_RESTIC_BINARY以验证真实快照入口")
	}
	root, err := os.MkdirTemp("/tmp", "unimi-snapshot-entry-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	home, project, vault, repository := filepath.Join(root, "home"), filepath.Join(root, "project"), filepath.Join(root, "vault"), filepath.Join(root, "repository")
	for _, dir := range []string{home, project} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(project, "file.txt"), []byte("snapshot v1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	configuration := fmt.Sprintf("[node]\nid=\"node_snapshot\"\nprofile=\"minimal\"\nlisten=\"unix\"\n[plugins]\nenabled=[\"files\",\"keynode\",\"restic\"]\n[roles]\n\"secret.backend\"=\"keynode\"\n[plugin.keynode]\ndirectory=%q\n[plugin.restic]\nbinary=%q\nlocation=\"local\"\naccess=\"direct\"\n[plugin.restic.repositories.ws_snapshot]\npath=%q\npassword_ref=\"secret://restic/snapshot\"\n", vault, binary, repository)
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(configuration), 0600); err != nil {
		t.Fatal(err)
	}
	if err := KeynodeInitialize(context.Background(), home, func(KeynodeInitialization) error { return nil }); err != nil {
		t.Fatal(err)
	}
	stop := nodeEntryService(t, home, "node_snapshot", project, ServeOptions{})
	defer stop()
	if _, err := os.Stat(repository); !os.IsNotExist(err) {
		t.Fatal("serve created repository before a snapshot request")
	}
	if _, err := ManageSecrets(context.Background(), home, "set", SecretAdminRequest{Ref: "secret://restic/snapshot", Value: []byte("isolated-snapshot-entry-test-key")}); err != nil {
		t.Fatal(err)
	}
	register := nodeEntryRequest("workspace.register", map[string]any{"workspace": "ws_snapshot", "label": "snapshot fixture", "kind": "plain", "node": "node_snapshot", "path": ".", "path_name": "project"})
	register.IdempotencyKey = "register"
	nodeEntryLocal(t, home, register)
	create := nodeEntryRequest("snapshot.create", map[string]any{"workspace": "ws_snapshot"})
	create.IdempotencyKey = "first"
	first := nodeEntryLocal(t, home, create)
	id := first.Data.(map[string]any)["work"].(string)
	wait := nodeEntryLocal(t, home, nodeEntryRequest("work.wait", map[string]any{"work": id, "timeout": 60}))
	if wait.Data.(map[string]any)["state"] != "succeeded" {
		t.Fatalf("snapshot work: %+v", wait.Data)
	}
	if _, err := os.Stat(filepath.Join(repository, "config")); err != nil {
		t.Fatal("first create did not initialize repository", err)
	}
	replay := nodeEntryLocal(t, home, create)
	if replay.Op != first.Op {
		t.Fatal("idempotency did not preserve original operation")
	}
	db := nodeEntryDB(t, home)
	var initialized int
	if err := db.QueryRow(`SELECT count(*) FROM work_attempt WHERE work=? AND kind='restic.init'`, id).Scan(&initialized); err != nil || initialized != 1 {
		t.Fatal("init was not recorded in original Work", initialized, err)
	}
	if err := os.WriteFile(filepath.Join(project, "file.txt"), []byte("snapshot v2\n"), 0600); err != nil {
		t.Fatal(err)
	}
	create.IdempotencyKey = "second"
	second := nodeEntryLocal(t, home, create)
	secondID := second.Data.(map[string]any)["work"].(string)
	wait = nodeEntryLocal(t, home, nodeEntryRequest("work.wait", map[string]any{"work": secondID, "timeout": 60}))
	if wait.Data.(map[string]any)["state"] != "succeeded" {
		t.Fatalf("second snapshot work: %+v", wait.Data)
	}
	if err := db.QueryRow(`SELECT count(*) FROM work_attempt WHERE kind='restic.init'`).Scan(&initialized); err != nil || initialized != 1 {
		t.Fatal("existing repository initialized again", initialized, err)
	}
	list := nodeEntryLocal(t, home, nodeEntryRequest("snapshot.list", map[string]any{"workspace": "ws_snapshot"}))
	rows := list.Data.([]any)
	if len(rows) != 2 {
		t.Fatal("snapshot count", len(rows))
	}
	for _, item := range rows {
		snapshot := item.(map[string]any)["snapshot"].(string)
		verified := nodeEntryLocal(t, home, nodeEntryRequest("snapshot.verify", map[string]any{"workspace": "ws_snapshot", "snapshot": snapshot, "location": "local"}))
		verifiedID := verified.Data.(map[string]any)["work"].(string)
		result := nodeEntryLocal(t, home, nodeEntryRequest("work.wait", map[string]any{"work": verifiedID, "timeout": 60}))
		if result.Data.(map[string]any)["state"] != "succeeded" {
			t.Fatal("verify failed", result.Data)
		}
	}
	stop()
	stop = nodeEntryService(t, home, "node_snapshot", project, ServeOptions{})
	defer stop()
	after := nodeEntryLocal(t, home, nodeEntryRequest("snapshot.list", map[string]any{"workspace": "ws_snapshot"}))
	if len(after.Data.([]any)) != 2 {
		t.Fatal("snapshot records lost after restart")
	}
	data, _ := json.Marshal(map[string]any{"snapshots": 2, "initializations": initialized, "same_work_initialization": true, "replay_same_op": true, "restart_preserved": true})
	t.Log(string(data))
}
