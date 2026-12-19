package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/op"
)

func pairingService(t *testing.T, home, node, address string) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- ServeWithOptions(ctx, home, node, "", false, ServeOptions{PeerListen: address}) }()
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(12 * time.Second):
			t.Error("pairing service cleanup timeout")
		}
	}
	t.Cleanup(stop)
	deadline := time.Now().Add(5 * time.Second)
	for {
		result, err := Call(context.Background(), home, op.Request{Name: "hub.overview"})
		if err == nil && result.Err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("pairing service not ready", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	return stop
}

func pairingAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	_ = listener.Close()
	return address
}

func TestPairingEntryLifecycle(t *testing.T) {
	root, err := os.MkdirTemp("/tmp", "unimi-pair-entry-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	a, b := filepath.Join(root, "a"), filepath.Join(root, "b")
	address := pairingAddress(t)
	stop := pairingService(t, a, "node_inviter", address)
	ctx := context.Background()
	code, err := Invite(ctx, a, "first", "https://"+address+"/pair", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	again, err := Invite(ctx, a, "first", "https://"+address+"/pair", time.Minute)
	if err != nil || again != code {
		t.Fatal("same key did not return same secret", err)
	}
	receipt, err := Join(ctx, b, "node_joiner", code)
	if err != nil {
		t.Fatal(err)
	}
	retry, err := Join(ctx, b, "node_joiner", code)
	if err != nil || retry.Signature != receipt.Signature {
		t.Fatal("receipt recovery failed", err)
	}
	if _, err := Join(ctx, b, "node_changed", code); err == nil || errs.Normalize(err).Reason != "node_identity_conflict" {
		t.Fatal("different node must retain its conflict reason", err)
	}
	pending, err := Invite(ctx, a, "pending", "https://"+address+"/pair", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	stop()
	stop = pairingService(t, a, "node_inviter", address)
	if _, err := Invite(ctx, a, "pending", "https://"+address+"/pair", time.Minute); err == nil || !strings.Contains(err.Error(), "过期") {
		t.Fatal("restart did not expire old key", err)
	}
	if _, err := Join(ctx, filepath.Join(root, "expired"), "node_expired", pending); err == nil || errs.Normalize(err).Reason != "invitation_expired" {
		t.Fatal("expired invitation must retain its expiry reason", err)
	}
	stop()
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(code, "unimi-join:"))
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		Credential string `json:"credential"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	credential, err := base64.RawURLEncoding.DecodeString(wire.Credential)
	if err != nil {
		t.Fatal(err)
	}
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, secret := range [][]byte{[]byte(code), []byte("unimi-join:"), []byte(wire.Credential), credential} {
			if bytes.Contains(data, secret) {
				t.Errorf("secret persisted in %s", path)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(a, "state", "unimi.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var starts, ends, audits, cached int
	for query, dest := range map[string]*int{`SELECT count(*) FROM op_log WHERE name='node.invite'`: &starts, `SELECT count(*) FROM op_log WHERE name='node.invite' AND ended_at IS NOT NULL`: &ends, `SELECT count(*) FROM audit WHERE action='node.invite'`: &audits, `SELECT count(*) FROM res_node WHERE is_self=0 AND can_act_for!='[]'`: &cached} {
		if err := db.QueryRow(query).Scan(dest); err != nil {
			t.Fatal(err)
		}
	}
	if starts != 4 || ends != starts || audits != starts || cached != 0 {
		t.Fatalf("start/end/audit/grants %d/%d/%d/%d", starts, ends, audits, cached)
	}
}

func TestPairingJoinRejectsIdentityAndPin(t *testing.T) {
	root, err := os.MkdirTemp("/tmp", "unimi-pair-reject-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	a, b := filepath.Join(root, "a"), filepath.Join(root, "b")
	address := pairingAddress(t)
	stopA := pairingService(t, a, "node_inviter", address)
	defer stopA()
	stopB := pairingService(t, b, "node_existing", "")
	stopB()
	code, err := Invite(context.Background(), a, "reject", "https://"+address+"/pair", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(b, "state", "unimi.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var before, after string
	if err := db.QueryRow(`SELECT id FROM authz_principal`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if _, err := Join(context.Background(), b, "node_existing", code); err == nil {
		t.Fatal("different principal accepted")
	}
	if err := db.QueryRow(`SELECT id FROM authz_principal`).Scan(&after); err != nil || before != after {
		t.Fatal("existing principal changed", err)
	}
	// 已存在的共享用户B允许配对；本机入口仍绑定A，B权限保持原值。
	var bindingBefore, bindingAfter string
	if err := db.QueryRow(`SELECT principal FROM authz_client WHERE auth_kind='local'`).Scan(&bindingBefore); err != nil {
		t.Fatal(err)
	}
	decoded, _ := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(code, "unimi-join:"))
	var invitationIdentity struct {
		Principal string `json:"principal"`
	}
	if err := json.Unmarshal(decoded, &invitationIdentity); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO authz_principal(id,label,is_owner,created_at) VALUES(?,?,0,?)`, invitationIdentity.Principal, "已有共享用户", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := Join(context.Background(), b, "node_existing", code); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT principal FROM authz_client WHERE auth_kind='local'`).Scan(&bindingAfter); err != nil {
		t.Fatal(err)
	}
	var owner bool
	if err := db.QueryRow(`SELECT is_owner FROM authz_principal WHERE id=?`, invitationIdentity.Principal).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	if bindingBefore != bindingAfter || bindingAfter != before || owner {
		t.Fatal("join switched local identity or elevated existing shared user")
	}
	code, err = Invite(context.Background(), a, "reject-pin", "https://"+address+"/pair", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(code, "unimi-join:"))
	var wire map[string]any
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	wire["fingerprint"] = "sha256:" + base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	raw, _ = json.Marshal(wire)
	wrong := "unimi-join:" + base64.RawURLEncoding.EncodeToString(raw)
	newHome := filepath.Join(root, "wrongpin")
	if _, err := Join(context.Background(), newHome, "node_wrongpin", wrong); err == nil {
		t.Fatal("wrong TLS pin accepted")
	}
	wrongDB, err := sql.Open("sqlite", filepath.Join(newHome, "state", "unimi.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer wrongDB.Close()
	var principals, peers int
	if err := wrongDB.QueryRow(`SELECT count(*) FROM authz_principal`).Scan(&principals); err != nil {
		t.Fatal(err)
	}
	if err := wrongDB.QueryRow(`SELECT count(*) FROM res_node WHERE is_self=0`).Scan(&peers); err != nil {
		t.Fatal(err)
	}
	if principals != 0 || peers != 0 {
		t.Fatal("failed verification initialized invited identity")
	}
	if err := Serve(context.Background(), newHome, "node_wrongpin", "", false); err == nil || !strings.Contains(err.Error(), "未确认配对") {
		t.Fatal("serve created a conflicting owner", err)
	}
	// 错误指纹未消耗生成端邀请码，原邀请码仍可正常完成。
	if _, err := Join(context.Background(), filepath.Join(root, "valid"), "node_valid", code); err != nil {
		t.Fatal(err)
	}
}

func TestPairingInviteRequiresEnabledLocalOwner(t *testing.T) {
	root, err := os.MkdirTemp("/tmp", "unimi-pair-owner-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	home := filepath.Join(root, "home")
	stop := pairingService(t, home, "node_owner", "")
	defer stop()
	if _, err := Invite(context.Background(), home, "disabled", "https://127.0.0.1:1/pair", time.Minute); err == nil || !strings.Contains(err.Error(), "peer-listen") {
		t.Fatal("disabled listener issued invitation", err)
	}
	db, err := sql.Open("sqlite", filepath.Join(home, "state", "unimi.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE authz_client SET run_profile='read_only'`); err != nil {
		t.Fatal(err)
	}
	if _, err := Invite(context.Background(), home, "readonly", "https://127.0.0.1:1/pair", time.Minute); err == nil || !strings.Contains(err.Error(), "主人权限") {
		t.Fatal("read-only owner allowed", err)
	}
	var denied int
	if err := db.QueryRow(`SELECT count(*) FROM audit WHERE action='node.invite' AND decision='denied'`).Scan(&denied); err != nil || denied != 1 {
		t.Fatal("missing denial audit", err)
	}
	stop()
	// 0097：节点面可以监听非回环地址（身份靠签名握手，握手前限速），但必须是 IP:端口。
	for _, address := range []string{"localhost:9443", "nas:9443", "127.0.0.1", "[::]"} {
		if err := ServeWithOptions(context.Background(), filepath.Join(root, strings.NewReplacer(":", "-", "[", "", "]", "").Replace(address)), "node_badlisten", "", false, ServeOptions{PeerListen: address}); err == nil || !strings.Contains(err.Error(), "IP:端口") {
			t.Fatal("non-IP peer listen accepted", address, err)
		}
	}
}
