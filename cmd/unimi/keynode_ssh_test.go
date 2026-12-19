package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/store"
	"github.com/wqfc09/unimi/internal/app"
	"golang.org/x/sys/unix"
)

const (
	sshFixtureRef      = "secret://ssh/fixture"
	sshFixturePassword = "offline-ssh-fixture-value"
)

func TestSSHPasswordCLIInheritsPipeAndKeepsValuePrivate(t *testing.T) {
	home, state := startSSHCLIService(t)
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	output, err := sshCommand(t, home, sshFixtureRef, "3", write)
	_ = write.Close()
	if err != nil || len(output) != 0 {
		t.Fatalf("授权的 CLI 应成功且无常规输出，错误为 %v，输出长度为 %d", err, len(output))
	}
	sshpass, err := exec.LookPath("sshpass")
	if err != nil {
		data, err := io.ReadAll(read)
		if err != nil || !bytes.Equal(data, []byte(sshFixturePassword+"\n")) {
			t.Fatal("匿名管道内容不匹配")
		}
		t.Log("未安装 sshpass；已核对继承管道交付")
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, sshpass, "-d", "3", os.Args[0], "-test.run=^TestSSHPasswordProcess$")
		cmd.Env = []string{"UNIMI_SSH_PASSWORD_TEST_MODE=tty"}
		cmd.ExtraFiles = []*os.File{read}
		if output, err := cmd.CombinedOutput(); err != nil || bytes.Contains(output, []byte(sshFixturePassword)) {
			t.Fatalf("sshpass 离线终端验证失败，错误为 %v，输出长度为 %d", err, len(output))
		}
	}
	assertDeniedSSHReference(t, home, "secret://ssh/ungranted")
	if _, err := state.DB().Exec(`UPDATE authz_client SET run_profile='read_only' WHERE auth_kind='local'`); err != nil {
		t.Fatal(err)
	}
	assertDeniedSSHReference(t, home, sshFixtureRef)
	var allowed, denied int
	if err := state.DB().QueryRow(`SELECT sum(decision='allowed'),sum(decision='denied') FROM audit WHERE action='secret.ssh-password'`).Scan(&allowed, &denied); err != nil || allowed != 1 || denied != 2 {
		t.Fatalf("未记录精确授权与两次拒绝：%d %d %v", allowed, denied, err)
	}
	for _, path := range []string{filepath.Join(home, "state", "unimi.db"), filepath.Join(home, "state", "unimi.db-wal")} {
		data, err := os.ReadFile(path)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if bytes.Contains(data, []byte(sshFixturePassword)) {
			t.Fatal("发现数据库包含明文测试密码")
		}
	}
}

func TestSSHPasswordCLIRejectsNonAnonymousOutputs(t *testing.T) {
	home := t.TempDir()
	f, err := os.CreateTemp(home, "output")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	fifoPath := filepath.Join(home, "fifo")
	if err := unix.Mkfifo(fifoPath, 0600); err != nil {
		t.Fatal(err)
	}
	fifoReader, err := unix.Open(fifoPath, unix.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fifoReader)
	fifoWriter, err := unix.Open(fifoPath, unix.O_WRONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	fifo := os.NewFile(uintptr(fifoWriter), "fixture FIFO")
	defer fifo.Close()
	for _, candidate := range []struct {
		fd   string
		file *os.File
	}{{"1", nil}, {"2", nil}, {"3", f}, {"3", fifo}} {
		output, err := sshCommand(t, home, sshFixtureRef, candidate.fd, candidate.file)
		if err == nil || !bytes.Contains(output, []byte("匿名管道写端")) {
			t.Fatalf("无效输出 fd %s 未在连服务前被拒绝，错误为 %v，输出长度为 %d", candidate.fd, err, len(output))
		}
	}
}

func assertDeniedSSHReference(t *testing.T, home, ref string) {
	t.Helper()
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	output, err := sshCommand(t, home, ref, "3", write)
	_ = write.Close()
	if err == nil || bytes.Contains(output, []byte(sshFixturePassword)) {
		t.Fatal("未授权的引用成功或泄漏")
	}
	data, err := io.ReadAll(read)
	if err != nil || len(data) != 0 {
		t.Fatal("未授权的请求向管道写入了数据")
	}
}

func sshCommand(t *testing.T, home, ref, fd string, file *os.File) ([]byte, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSSHPasswordProcess$", "--", "--home", home, "secret", "ssh-password", "--ref", ref, "--fd", fd)
	cmd.Env = []string{"UNIMI_SSH_PASSWORD_TEST_MODE=cli"}
	if file != nil {
		cmd.ExtraFiles = []*os.File{file}
	}
	return cmd.CombinedOutput()
}

func TestSSHPasswordProcess(t *testing.T) {
	switch os.Getenv("UNIMI_SSH_PASSWORD_TEST_MODE") {
	case "cli":
		root := command()
		root.SetArgs(os.Args[3:])
		if err := root.Execute(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	case "tty":
		terminal, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
		if err != nil {
			os.Exit(1)
		}
		defer terminal.Close()
		stty := exec.Command("/bin/stty", "-echo")
		stty.Stdin = terminal
		if err := stty.Run(); err != nil {
			os.Exit(1)
		}
		if _, err := fmt.Fprint(terminal, "Password: "); err != nil {
			os.Exit(1)
		}
		value, err := bufio.NewReader(terminal).ReadString('\n')
		if err != nil || value != sshFixturePassword+"\n" {
			os.Exit(1)
		}
		os.Exit(0)
	}
}

func startSSHCLIService(t *testing.T) (string, *store.Store) {
	t.Helper()
	home, err := os.MkdirTemp("/tmp", "unimi-ssh-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	ctx := context.Background()
	const node = "node_sshfixture"
	principal := string(ids.NewPrincipal())
	state, err := store.Open(ctx, filepath.Join(home, "state", "unimi.db"), node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = state.Close() })
	if _, err := state.DB().Exec(`INSERT INTO authz_principal(id,label,is_owner,created_at) VALUES(?,'SSH fixture owner',1,1)`, principal); err != nil {
		t.Fatal(err)
	}
	config := fmt.Sprintf("[node]\nid=%q\nprofile=\"minimal\"\nlisten=\"unix\"\n[plugins]\nenabled=[\"keynode\"]\n[roles]\n\"secret.backend\"=\"keynode\"\n[plugin.keynode]\ndirectory=%q\n[[plugin.keynode.grants]]\nnode=%q\nprincipal=%q\nrefs=[%q]\n",
		node, filepath.Join(home, "vault"), node, principal, sshFixtureRef)
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	if err := app.KeynodeInitialize(ctx, home, func(app.KeynodeInitialization) error { return nil }); err != nil {
		t.Fatal(err)
	}
	serving, stop := context.WithCancel(ctx)
	ended := make(chan error, 1)
	go func() { ended <- app.Serve(serving, home, node, "", false) }()
	t.Cleanup(func() {
		stop()
		if err := <-ended; err != nil {
			t.Error(err)
		}
	})
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		result, err := app.Call(ctx, home, op.Request{Name: "tools.search"})
		if err == nil && result.Err == nil {
			if _, err := app.ManageSecrets(ctx, home, "set", app.SecretAdminRequest{Ref: sshFixtureRef, Value: []byte(sshFixturePassword)}); err != nil {
				t.Fatal(err)
			}
			return home, state
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("SSH 测试服务未就绪")
	return "", nil
}
