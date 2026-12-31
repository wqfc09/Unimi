package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/pem"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/wqfc09/unimi/internal/unimissh"
	"github.com/wqfc09/unimi/unimifs"
)

func TestSFTPCopy(t *testing.T) {
	key := func() string {
		_, secret, err := ed25519.GenerateKey(nil)
		if err != nil {
			t.Fatal(err)
		}
		block, err := ssh.MarshalPrivateKey(secret, "")
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "key")
		if err := os.WriteFile(path, pem.EncodeToMemory(block), 0600); err != nil {
			t.Fatal(err)
		}
		signer, err := ssh.NewSignerFromKey(secret)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path+".pub", ssh.MarshalAuthorizedKey(signer.PublicKey()), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	host, identity := key(), key()
	local, remote := t.TempDir(), t.TempDir()
	server := unimissh.ServerConfig{Root: remote, User: "owner", HostKeyFile: host, AuthorizedKeyFile: identity + ".pub", SFTPRead: true, SFTPCreate: true}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	result := make(chan error, 1)
	go func() { result <- server.Serve(ctx, ln) }()
	defer func() {
		cancel()
		if err := <-result; err != nil {
			t.Error(err)
		}
	}()
	var out bytes.Buffer
	flags := []string{"-root", local, "-addr", ln.Addr().String(), "-user", "owner", "-identity", identity, "-host-key", host + ".pub"}
	call := func(args ...string) error { return run(ctx, append(flags, args...), &out) }
	args := append(flags[2:], "-sshfs", filepath.Join(local, "missing"), "mount", t.TempDir())
	if err := run(ctx, args, &out); err == nil || !strings.Contains(err.Error(), "list/get") {
		t.Fatal("缺失依赖时应提示普通目录退路", err)
	}
	data := bytes.Repeat([]byte{0, 255, 1}, 99000)
	if err := os.WriteFile(filepath.Join(local, "source.bin"), data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := call("put", "source.bin", "样本.bin"); err != nil {
		t.Fatal(err)
	}
	if err := call("list", "."); err != nil || !bytes.Contains(out.Bytes(), []byte("样本.bin")) {
		t.Fatal(out.String(), err)
	}
	if err := call("get", "样本.bin", "returned.bin"); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(local, "returned.bin")); err != nil || !bytes.Equal(got, data) {
		t.Fatal("round trip mismatch", err)
	}
	for _, args := range [][]string{{"get", "样本.bin", "returned.bin"}, {"put", "source.bin", "样本.bin"}, {"put", "../source.bin", "outside"}, {"get", "样本.bin", "../outside"}, {"list", "../"}} {
		if err := call(args...); err == nil {
			t.Fatal("unexpected success", args)
		}
	}
	if err := os.Truncate(filepath.Join(local, "source.bin"), unimifs.MaxFileBytes+1); err != nil {
		t.Fatal(err)
	}
	if err := call("put", "source.bin", "large.bin"); err == nil {
		t.Fatal("large file uploaded")
	}
	if entries, err := os.ReadDir(remote); err != nil || len(entries) != 1 {
		t.Fatal("unexpected remote files", entries, err)
	}
}
