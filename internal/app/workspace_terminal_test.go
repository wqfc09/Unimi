package app

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/crypto/ssh"

	"github.com/wqfc09/unimi/internal/unimissh"
)

func TestWorkspaceTerminalTicketResumeAndRevocation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows PTY unavailable")
	}
	root, err := os.MkdirTemp("/tmp", "unimi-terminal-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	dir := filepath.Join(root, "workspace")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	writeTerminalKeys(t, root)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg := unimissh.ServerConfig{User: "owner", HostKeyFile: root + "/host", AuthorizedKeyFile: root + "/owner.pub", Root: dir, Shell: true}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	done := make(chan error, 1)
	go func() { done <- cfg.Serve(ctx, ln) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	config := fmt.Sprintf(`[[terminal]]
node = "node_client"
workspace = "ws_shell"
address = %q
user = "owner"
identity_file = %q
host_public_key_file = %q
`, ln.Addr().String(), root+"/owner", root+"/host.pub")
	path := root + "/terminal.toml"
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	f := &clientFaceFixture{home: root + "/h", address: pairingAddress(t)}
	f.stop = nodeEntryService(t, f.home, "node_client", dir, ServeOptions{ClientListen: f.address, TerminalConfig: path})
	register := nodeEntryRequest("workspace.register", map[string]any{"workspace": "ws_shell", "label": "Shell", "kind": "plain", "node": "node_client", "path": ".", "path_name": "project"})
	register.IdempotencyKey = "register-terminal"
	nodeEntryLocal(t, f.home, register)
	cookie := f.login(t)
	origin := "http://" + f.address
	ticket := func(session string) (string, string) {
		body, _ := json.Marshal(map[string]any{"node": "node_client", "workspace": "ws_shell", "cols": 80, "rows": 24, "session": session})
		status, result, _ := f.do(t, "POST", "/api/workspaces/terminal/ticket", body, cookie, map[string]string{"Origin": origin})
		if status != 200 || result.Err != nil {
			t.Fatalf("ticket: %d %+v", status, result.Err)
		}
		data := result.Data.(map[string]any)
		return data["ticket"].(string), data["session"].(string)
	}
	dial := func(key string) *websocket.Conn {
		header := http.Header{"Cookie": {cookie.String()}, "Origin": {origin}}
		ws, _, err := websocket.Dial(ctx, "ws://"+f.address+"/api/workspaces/terminal/ws", &websocket.DialOptions{HTTPHeader: header})
		if err != nil {
			t.Fatal(err)
		}
		if err := ws.Write(ctx, websocket.MessageText, []byte(fmt.Sprintf(`{"ticket":%q}`, key))); err != nil {
			t.Fatal(err)
		}
		return ws
	}
	run := func(ws *websocket.Conn, command, want string) {
		kind, ready, err := ws.Read(ctx)
		if err != nil || kind != websocket.MessageText || string(ready) != `{"ready":true}` {
			t.Fatalf("terminal not ready: %q %v", ready, err)
		}
		if err := ws.Write(ctx, websocket.MessageBinary, []byte(command+"\n")); err != nil {
			t.Fatal(err)
		}
		var got string
		for !strings.Contains(got, want) {
			_, chunk, err := ws.Read(ctx)
			if err != nil {
				t.Fatalf("output %q: %v", got, err)
			}
			got += string(chunk)
		}
	}
	key, id := ticket("")
	ws := dial(key)
	defer ws.CloseNow()
	run(ws, "v=续接; echo 已设置-$v", "已设置-续接")
	replay := dial(key)
	defer replay.CloseNow()
	if _, _, err := replay.Read(ctx); websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Fatalf("ticket replay: %v", err)
	}
	ws.Close(websocket.StatusNormalClosure, "")
	next, _ := ticket(id)
	resumed := dial(next)
	defer resumed.CloseNow()
	run(resumed, "echo 仍可-$v", "仍可-续接")
	if _, result, _ := f.do(t, "POST", "/api/logout", nil, cookie, map[string]string{"Origin": origin}); result.Err != nil {
		t.Fatal(result.Err)
	}
	wait, stop := context.WithTimeout(ctx, 8*time.Second)
	defer stop()
	for {
		if _, _, err := resumed.Read(wait); err != nil {
			if wait.Err() != nil {
				t.Fatal("logout did not stop terminal")
			}
			break
		}
	}
}

func writeTerminalKeys(t *testing.T, root string) {
	t.Helper()
	for _, name := range []string{"owner", "host"} {
		public, private, err := ed25519.GenerateKey(nil)
		if err != nil {
			t.Fatal(err)
		}
		block, err := ssh.MarshalPrivateKey(private, "")
		if err != nil {
			t.Fatal(err)
		}
		key, err := ssh.NewPublicKey(public)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, name), pem.EncodeToMemory(block), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, name+".pub"), ssh.MarshalAuthorizedKey(key), 0600); err != nil {
			t.Fatal(err)
		}
	}
}
