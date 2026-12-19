package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wqfc09/unimi/plugins/storage-restic"
)

const (
	remoteCheckoutWorkspace      = "ws_snapshot"
	remoteCheckoutPassword       = "fixture-pass"
	remoteCheckoutSecretRef      = "secret://restic/snapshot"
	remoteCheckoutRemote         = "fixture"
	remoteCheckoutSourceLocation = "fixture-local"
	remoteCheckoutLocation       = "fixture-remote"
	remoteCheckoutRoot           = "repository"
)

// 验证固定快照只能从隔离的 rclone Restic 后端完成公开取件。
func TestSnapshotEntryRealResticRemoteCheckout(t *testing.T) {
	resticBinary, rcloneBinary := os.Getenv("UNIMI_RESTIC_BINARY"), os.Getenv("UNIMI_RCLONE_BINARY")
	if resticBinary == "" || rcloneBinary == "" {
		t.Skip("设置 UNIMI_RESTIC_BINARY 与 UNIMI_RCLONE_BINARY 以运行真实远端取件验收")
	}
	if !filepath.IsAbs(resticBinary) || !filepath.IsAbs(rcloneBinary) {
		t.Fatal("UNIMI_RESTIC_BINARY 与 UNIMI_RCLONE_BINARY 必须使用绝对路径")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	root, err := os.MkdirTemp("/tmp", "unimi-snap-checkout-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	home, project := filepath.Join(root, "home"), filepath.Join(root, "project")
	vault, localRepository := filepath.Join(root, "vault"), filepath.Join(root, "source-repository")
	remoteRoot, rcloneTemp := filepath.Join(root, "rclone-root"), filepath.Join(root, "rclone-temp")
	for _, dir := range []string{home, project, remoteRoot} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	firstPayload, secondPayload := "version A: "+strings.Repeat("a", 256)+"\n", "version B: "+strings.Repeat("b", 256)+"\n"
	if len(firstPayload) != len(secondPayload) || firstPayload == secondPayload {
		t.Fatal("fixed snapshot fixtures must be different contents of equal length")
	}
	if err := os.WriteFile(filepath.Join(project, "file.txt"), []byte(firstPayload), 0600); err != nil {
		t.Fatal(err)
	}
	writeSnapshotEntryConfig(t, home, vault, resticBinary, localRepository, remoteCheckoutSourceLocation, "direct", "")
	if err := KeynodeInitialize(ctx, home, func(KeynodeInitialization) error { return nil }); err != nil {
		t.Fatal(err)
	}
	stopNode := nodeEntryService(t, home, "node_snapshot", project, ServeOptions{})
	if _, err := ManageSecrets(ctx, home, "set", SecretAdminRequest{Ref: remoteCheckoutSecretRef, Value: []byte(remoteCheckoutPassword)}); err != nil {
		t.Fatal(err)
	}
	register := nodeEntryRequest("workspace.register", map[string]any{
		"workspace": remoteCheckoutWorkspace, "label": "remote checkout fixture", "kind": "plain",
		"node": "node_snapshot", "path": ".", "path_name": "project",
	})
	register.IdempotencyKey = "register"
	nodeEntryLocal(t, home, register)
	create := nodeEntryRequest("snapshot.create", map[string]any{"workspace": remoteCheckoutWorkspace})
	create.IdempotencyKey = "version-a"
	first := nodeEntryLocal(t, home, create)
	waitEntryWork(t, ctx, home, first.Data.(map[string]any)["work"].(string))
	firstIDs := entrySnapshotIDs(t, home)
	if len(firstIDs) != 1 {
		t.Fatalf("first formal snapshot count: %d", len(firstIDs))
	}
	if err := os.WriteFile(filepath.Join(project, "file.txt"), []byte(secondPayload), 0600); err != nil {
		t.Fatal(err)
	}
	create.IdempotencyKey = "version-b"
	second := nodeEntryLocal(t, home, create)
	waitEntryWork(t, ctx, home, second.Data.(map[string]any)["work"].(string))
	snapshots := entrySnapshotIDs(t, home)
	if len(snapshots) != 2 || snapshots[0] != firstIDs[0] {
		t.Fatalf("formal snapshot ids do not preserve both fixed versions: %v", snapshots)
	}

	config := remoteCheckoutRcloneConfig(t, remoteRoot)
	listen := unusedLoopbackAddress(t)
	server := startRemoteCheckoutRclone(t, ctx, rcloneBinary, listen, rcloneTemp, config)
	closeServer := func() {
		if server == nil {
			return
		}
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer closeCancel()
		if err := server.Close(closeCtx); err != nil {
			t.Errorf("rclone serve restic cleanup: %v", err)
		}
		server = nil
	}
	t.Cleanup(closeServer)
	sourceNativeIDs := resticNativeSnapshotIDs(t, ctx, resticBinary, localRepository)
	if len(sourceNativeIDs) != 2 {
		t.Fatal("local source repository is missing a formal snapshot receipt")
	}
	remoteRepository := "rest:http://" + listen + "/"
	runAcceptanceRestic(t, ctx, resticBinary, remoteRepository, localRepository, "init", "--copy-chunker-params")
	for _, snapshotID := range snapshots {
		nativeID := sourceNativeIDs[snapshotID]
		if nativeID == "" {
			t.Fatalf("source restic receipt missing for fixed snapshot %s", snapshotID)
		}
		runAcceptanceRestic(t, ctx, resticBinary, remoteRepository, localRepository, "copy", nativeID)
	}
	closeServer()
	server = startRemoteCheckoutRclone(t, ctx, rcloneBinary, listen, rcloneTemp, config)
	stopNode()
	if err := os.Remove(filepath.Join(project, "file.txt")); err != nil {
		t.Fatal(err)
	}
	sourceEntries, err := os.ReadDir(project)
	if err != nil || len(sourceEntries) != 0 {
		t.Fatalf("authority source must be empty before checkout: entries=%d err=%v", len(sourceEntries), err)
	}
	isolatedRepository := localRepository + "-isolated"
	if err := os.Rename(localRepository, isolatedRepository); err != nil {
		t.Fatal("cannot isolate source repository before checkout")
	}
	_, sourceRepositoryErr := os.Stat(localRepository)
	if !os.IsNotExist(sourceRepositoryErr) {
		t.Fatalf("original local repository path remains visible: %v", sourceRepositoryErr)
	}
	if _, err := os.Stat(isolatedRepository); err != nil {
		t.Fatal("isolated source repository was not retained")
	}
	writeSnapshotEntryConfig(t, home, vault, resticBinary, remoteRepository, remoteCheckoutLocation, "restore", "read")
	stopNode = nodeEntryService(t, home, "node_snapshot", project, ServeOptions{})
	defer stopNode()
	checkoutsRoot := filepath.Join(home, "checkouts")
	checkoutEntries, err := os.ReadDir(checkoutsRoot)
	if err != nil || len(checkoutEntries) != 0 {
		t.Fatalf("private checkout root must start empty: entries=%d err=%v", len(checkoutEntries), err)
	}

	db := nodeEntryDB(t, home)
	expected := map[string]string{snapshots[0]: firstPayload, snapshots[1]: secondPayload}
	evidence := make([]map[string]any, 0, len(snapshots))
	for _, snapshotID := range snapshots {
		start := nodeEntryLocal(t, home, nodeEntryRequest("workspace.checkout", map[string]any{
			"workspace": remoteCheckoutWorkspace, "snapshot": snapshotID,
		}))
		workID := start.Data.(map[string]any)["work"].(string)
		workRecord := waitEntryWork(t, ctx, home, workID)
		if workRecord["state"] != "succeeded" {
			t.Fatalf("workspace.checkout work ended in %v", workRecord["state"])
		}
		workResult, ok := workRecord["result"].(map[string]any)
		if !ok || workResult["error"] != nil {
			t.Fatalf("workspace.checkout result missing: %v", workRecord["result"])
		}
		checkout, ok := workResult["data"].(map[string]any)
		if !ok {
			t.Fatalf("workspace.checkout public receipt missing: %v", workResult)
		}
		checkoutID, _ := checkout["id"].(string)
		location, _ := checkout["location"].(string)
		if checkout["workspace"] != remoteCheckoutWorkspace || checkout["snapshot"] != snapshotID || checkout["method"] != "restic_restore" || location != remoteCheckoutLocation || checkout["path_ref"] != checkoutID || !strings.HasPrefix(checkoutID, "co_") {
			t.Fatalf("checkout receipt lost fixed snapshot or backend binding: %+v", checkout)
		}
		var replicaID string
		if err := db.QueryRowContext(ctx, `SELECT coalesce(replica_id,'') FROM p_filesystem_checkout WHERE id=?`, checkoutID).Scan(&replicaID); err != nil {
			t.Fatal(err)
		}
		if replicaID != "" {
			t.Fatalf("workspace.checkout unexpectedly materialized a Replica: %s", replicaID)
		}
		savedPath := filepath.Join(checkoutsRoot, checkoutID)
		payload, err := os.ReadFile(filepath.Join(savedPath, "file.txt"))
		if err != nil || string(payload) != expected[snapshotID] {
			t.Fatalf("fixed snapshot payload mismatch for %s (%d bytes): %v", snapshotID, len(payload), err)
		}
		var attemptKind, attemptState string
		var restored bool
		for _, value := range workRecord["attempts"].([]any) {
			attempt := value.(map[string]any)
			if attempt["kind"] != "restic.restore" {
				continue
			}
			attemptKind, _ = attempt["kind"].(string)
			attemptState, _ = attempt["state"].(string)
			result, _ := attempt["result"].(map[string]any)
			data, _ := result["data"].(map[string]any)
			restored, _ = data["restored"].(bool)
			break
		}
		if attemptState != "succeeded" || !restored {
			t.Fatalf("restic backend receipt not confirmed: kind=%s state=%s restored=%v", attemptKind, attemptState, restored)
		}
		evidence = append(evidence, map[string]any{
			"snapshot": snapshotID, "payload_bytes": len(payload), "checkout_id": checkoutID,
			"replica_id": nil, "backend_location": location, "backend_attempt": attemptKind,
			"backend_state": attemptState, "backend_restored": restored,
		})
	}
	var sourceLocation string
	if err := db.QueryRowContext(ctx, `SELECT location FROM res_placement WHERE workspace=? ORDER BY priority,location LIMIT 1`, remoteCheckoutWorkspace).Scan(&sourceLocation); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(map[string]any{
		"snapshots": evidence, "source_entry_count_before_checkout": len(sourceEntries),
		"source_repository_original_path": map[string]any{"state": "absent", "isolated_name": filepath.Base(isolatedRepository)},
		"source_location":                 sourceLocation, "checkout_location": remoteCheckoutLocation,
		"rclone_root_subdirectory": remoteCheckoutRoot, "checkout_entries_before": len(checkoutEntries),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Log(string(data))
}

func writeSnapshotEntryConfig(t *testing.T, home, vault, binary, repository, location, access, repositoryAccess string) {
	t.Helper()
	configuration := fmt.Sprintf("[node]\nid=\"node_snapshot\"\nprofile=\"minimal\"\nlisten=\"unix\"\n[plugins]\nenabled=[\"files\",\"keynode\",\"restic\"]\n[roles]\n\"secret.backend\"=\"keynode\"\n\"snapshot.store\"=\"restic\"\n[plugin.keynode]\ndirectory=%q\n[plugin.restic]\nbinary=%q\nlocation=%q\naccess=%q\n[plugin.restic.repositories.%s]\npath=%q\npassword_ref=%q\n", vault, binary, location, access, remoteCheckoutWorkspace, repository, remoteCheckoutSecretRef)
	if repositoryAccess != "" {
		configuration += fmt.Sprintf("access=%q\n", repositoryAccess)
	}
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(configuration), 0600); err != nil {
		t.Fatal(err)
	}
}

func remoteCheckoutRcloneConfig(t *testing.T, localRoot string) []byte {
	t.Helper()
	if configured := os.Getenv("UNIMI_ACCEPTANCE_RCLONE_CONFIG"); configured != "" {
		info, err := os.Stat(configured)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
			t.Fatal("UNIMI_ACCEPTANCE_RCLONE_CONFIG must name a private regular config file")
		}
		configuration, err := os.ReadFile(configured)
		if err != nil {
			t.Fatal("cannot load private rclone acceptance config")
		}
		if !hasSandboxedDriveRemote(configuration) {
			t.Fatal("private acceptance config must define fixture as a Drive remote with a root_folder_id")
		}
		return configuration
	}
	return []byte(fmt.Sprintf("[%s]\ntype = alias\nremote = %s\n", remoteCheckoutRemote, localRoot))
}

func hasSandboxedDriveRemote(configuration []byte) bool {
	inFixture := false
	var remoteType, rootFolderID string
	for _, line := range strings.Split(string(configuration), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			inFixture = strings.EqualFold(strings.TrimSpace(line[1:len(line)-1]), remoteCheckoutRemote)
			if inFixture {
				remoteType, rootFolderID = "", ""
			}
			continue
		}
		if !inFixture || line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if key, value, ok := strings.Cut(line, "="); ok {
			switch strings.ToLower(strings.TrimSpace(key)) {
			case "type":
				remoteType = strings.TrimSpace(value)
			case "root_folder_id":
				rootFolderID = strings.TrimSpace(value)
			}
		}
	}
	return strings.EqualFold(strings.Trim(remoteType, `"'`), "drive") && strings.Trim(rootFolderID, `"'`) != ""
}

func unusedLoopbackAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	return address
}

func startRemoteCheckoutRclone(t *testing.T, ctx context.Context, binary, listen, tempDir string, config []byte) *restic.RcloneResticServe {
	t.Helper()
	server, err := restic.StartRcloneResticServe(ctx, binary, restic.GDriveConfig{Remote: remoteCheckoutRemote, Root: remoteCheckoutRoot, Access: "append-only"}, listen, tempDir, config)
	if err != nil {
		t.Fatal(err)
	}
	readyCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := server.WaitUntilHealthy(readyCtx, 50*time.Millisecond); err != nil {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer closeCancel()
		if closeErr := server.Close(closeCtx); closeErr != nil {
			t.Errorf("rclone serve restic cleanup after startup failure: %v", closeErr)
		}
		t.Fatal("rclone serve restic did not become ready")
	}
	return server
}

func resticNativeSnapshotIDs(t *testing.T, ctx context.Context, binary, repository string) map[string]string {
	t.Helper()
	data := runAcceptanceRestic(t, ctx, binary, repository, "", "snapshots", "--json", "--no-lock", "--tag", "workspace="+remoteCheckoutWorkspace)
	var snapshots []struct {
		ID   string   `json:"id"`
		Tags []string `json:"tags"`
	}
	if err := json.Unmarshal(data, &snapshots); err != nil {
		t.Fatal("cannot parse isolated restic snapshot list")
	}
	result := make(map[string]string, len(snapshots))
	for _, snapshot := range snapshots {
		for _, tag := range snapshot.Tags {
			if strings.HasPrefix(tag, "unimi=") {
				result[strings.TrimPrefix(tag, "unimi=")] = snapshot.ID
			}
		}
	}
	return result
}

func runAcceptanceRestic(t *testing.T, ctx context.Context, binary, repository, fromRepository string, args ...string) []byte {
	t.Helper()
	commandArgs := []string{"--no-cache", "--repo", repository}
	if fromRepository != "" {
		commandArgs = append(commandArgs, "--from-repo", fromRepository)
	}
	command := exec.CommandContext(ctx, binary, append(commandArgs, args...)...)
	command.Env = []string{"PATH=/usr/bin:/bin", "LANG=C", "LC_ALL=C", "HOME=/nonexistent", "RESTIC_PASSWORD=" + remoteCheckoutPassword, "RESTIC_FROM_PASSWORD=" + remoteCheckoutPassword}
	var stdout bytes.Buffer
	command.Stdout, command.Stderr = &stdout, io.Discard
	if err := command.Run(); err != nil {
		t.Fatalf("isolated restic command failed: %v", err)
	}
	return stdout.Bytes()
}

func entrySnapshotIDs(t *testing.T, home string) []string {
	t.Helper()
	list := nodeEntryLocal(t, home, nodeEntryRequest("snapshot.list", map[string]any{"workspace": remoteCheckoutWorkspace}))
	rows := list.Data.([]any)
	ids := make([]string, 0, len(rows))
	for _, item := range rows {
		ids = append(ids, item.(map[string]any)["snapshot"].(string))
	}
	return ids
}

func waitEntryWork(t *testing.T, ctx context.Context, home, workID string) map[string]any {
	t.Helper()
	for {
		result, err := Call(ctx, home, nodeEntryRequest("work.wait", map[string]any{"work": workID, "timeout": 60}))
		if err != nil || result.Err != nil {
			t.Fatalf("work.wait %s: %v %v", workID, err, result.Err)
		}
		record := result.Data.(map[string]any)
		if state := record["state"]; state != "running" && state != "queued" && state != "cancel_requested" {
			return record
		}
		if ctx.Err() != nil {
			t.Fatalf("same work %s did not reach a terminal state before its deadline", workID)
		}
	}
}
