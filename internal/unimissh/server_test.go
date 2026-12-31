package unimissh

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func testKey(t *testing.T) string {
	t.Helper()
	_, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.MarshalPrivateKey(private, "")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(path, pem.EncodeToMemory(key), 0600); err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".pub", ssh.MarshalAuthorizedKey(s.PublicKey()), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func loopback(t *testing.T, cfg ServerConfig) (ClientConfig, context.Context, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg.User = "owner"
	cfg.HostKeyFile = testKey(t)
	id := testKey(t)
	cfg.AuthorizedKeyFile = id + ".pub"
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	result := make(chan error, 1)
	go func() { result <- cfg.Serve(ctx, ln) }()
	stop := func() {
		cancel()
		if err := <-result; err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(cancel)
	return ClientConfig{ln.Addr().String(), cfg.User, id, cfg.HostKeyFile + ".pub"}, ctx, stop
}

func TestFileGrantAndHostPin(t *testing.T) {
	dir := t.TempDir()
	client, ctx, stop := loopback(t, ServerConfig{Root: dir, SFTPRead: true})
	defer stop()
	wrong := client
	wrong.HostPublicKeyFile = client.IdentityFile + ".pub"
	if _, err := wrong.OpenSFTP(ctx); err == nil || !strings.Contains(err.Error(), "host key mismatch") {
		t.Fatalf("host identity check: %v", err)
	}
	wrong = client
	wrong.IdentityFile = testKey(t)
	if _, err := wrong.OpenSFTP(ctx); err == nil {
		t.Fatal("untrusted identity accepted")
	}
	if _, err := client.OpenCUA(ctx); err == nil {
		t.Fatal("file grant allowed CUA")
	}
	if _, err := client.OpenTerminal(ctx, 80, 24); err == nil {
		t.Fatal("file grant opened shell")
	}
	fs, err := client.OpenSFTP(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	if _, err := fs.Create("denied"); err == nil {
		t.Fatal("read grant allowed creation")
	}
	if runtime.GOOS != "windows" {
		if err := os.Symlink(filepath.Dir(dir), filepath.Join(dir, "outside")); err != nil {
			t.Fatal(err)
		}
		if _, err := fs.ReadDir("outside"); err == nil {
			t.Fatal("followed link out of root")
		}
	}
}

func TestSFTPDelivery(t *testing.T) {
	dir := t.TempDir()
	client, ctx, stop := loopback(t, ServerConfig{Root: dir, SFTPRead: true, SFTPCreate: true})
	defer stop()
	fs, err := client.OpenSFTP(ctx)
	if err != nil {
		t.Fatal(err)
	}
	data := bytes.Repeat([]byte{0, 1, 255}, 50000)
	file, err := fs.Create("样本.bin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write(data); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "样本.bin")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("published before CLOSE")
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	items, err := fs.ReadDir(".")
	if err != nil || len(items) != 1 || items[0].Name() != "样本.bin" {
		t.Fatalf("listing %v: %v", items, err)
	}
	f, err := fs.Open("样本.bin")
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(f)
	f.Close()
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("bad download %d: %v", len(got), err)
	}
	if _, err := fs.Create("样本.bin"); err == nil {
		t.Fatal("allowed overwrite")
	}
	large, err := fs.Create("large")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := large.WriteAt([]byte{1}, maxFileBytes); err == nil || large.Close() == nil {
		t.Fatal("oversize upload succeeded")
	}
	partial, err := fs.Create("partial")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := partial.Write([]byte("incomplete")); err != nil {
		t.Fatal(err)
	}
	fs.Close()
	stopCheck := time.Now().Add(2 * time.Second)
	for {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) == 1 && entries[0].Name() == "样本.bin" {
			break
		}
		if time.Now().After(stopCheck) {
			t.Fatalf("unexpected files after disconnect: %v", entries)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestTerminalPTY(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows PTY unavailable")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "marker"), []byte("工作区"), 0600); err != nil {
		t.Fatal(err)
	}
	client, ctx, stop := loopback(t, ServerConfig{Root: dir, Shell: true})
	defer stop()
	if _, err := client.OpenSFTP(ctx); err == nil {
		t.Fatal("shell grant opened SFTP")
	}
	term, err := client.OpenTerminal(ctx, 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	defer term.Close()
	if err := term.Resize(110, 38); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(term, "printf '结果%s ' \"$(cat marker)\"; stty size\n"); err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(term)
	var output string
	for !strings.Contains(output, "结果工作区 38 110") {
		line, err := r.ReadString('\n')
		output += line
		if err != nil {
			t.Fatalf("terminal output %q: %v", output, err)
		}
	}
}
