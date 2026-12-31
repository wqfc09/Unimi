//go:build darwin || linux

package app

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"

	"path/filepath"

	"syscall"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"github.com/wqfc09/unimi/internal/unimifs/sftpdir"
	"github.com/wqfc09/unimi/internal/unimissh"
	"github.com/wqfc09/unimi/unimifs/sshfs"
)

var sshfsBinary = flag.String("sshfs-binary", "", "实挂验收用的 SSHFS 绝对路径")

func TestSSHFSReverseReadOnly(t *testing.T) {
	addr := pairingAddress(t)
	f := setupNodeEntry(t, "wss://"+addr+"/node", addr)
	f.allow(t, "read")
	f.stopA()
	f.stopB()
	root := filepath.Dir(f.a)
	writeTerminalKeys(t, root)
	for _, item := range []struct{ home, node, peer string }{
		{f.a, "node_entry_a", "node='node_entry_b'\nroute='reverse'"},
		{f.b, "node_entry_b", fmt.Sprintf("node='node_entry_a'\nroute='direct'\nurl='wss://%s/node'\nkeep_connected=true", addr)},
	} {
		body := "[node]\nid='" + item.node + "'\nprofile='minimal'\nlisten='unix'\n[plugins]\nenabled=['files']\n[[peers]]\n" + item.peer + "\n"
		if err := os.WriteFile(filepath.Join(item.home, "config.toml"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	nodeEntryService(t, f.a, "node_entry_a", filepath.Join(root, "a-workspace"), ServeOptions{PeerListen: addr, SSHTo: []string{"node_entry_b"}})
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	ln, err := net.Listen("unix", filepath.Join(f.b, "run", "unimissh.sock"))
	if err != nil {
		t.Fatal(err)
	}
	server := unimissh.ServerConfig{Root: f.workspace, User: "reader", HostKeyFile: root + "/host", AuthorizedKeyFile: root + "/owner.pub", SFTPRead: true}
	done := make(chan error, 1)
	go func() { done <- server.Serve(ctx, ln) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	target := unimissh.ClientConfig{User: "reader", Address: "unix:" + filepath.Join(f.a, "run", "ssh-node_entry_b.sock"), IdentityFile: root + "/owner", HostPublicKeyFile: root + "/host.pub"}
	dir := sftpdir.Directory{Target: target}
	read := nodeEntryRequest("fs.read", map[string]any{"path": "unimi://entry-b/project/data.txt"})
	start := func(from ...string) func() {
		stop := nodeEntryService(t, f.b, "node_entry_b", f.workspace, ServeOptions{SSHFrom: from})
		for deadline := time.Now().Add(5 * time.Second); ; {
			res, err := CallNode(ctx, f.a, "node_entry_b", read)
			if err == nil && res.Err == nil {
				return stop
			}
			if time.Now().After(deadline) {
				t.Fatal("reverse", err, res.Err)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	stop := start("node_entry_a")
	if list, err := dir.List(ctx, "."); err != nil || len(list) == 0 {
		t.Fatal(list, err)
	}
	wrong := target
	wrong.HostPublicKeyFile = root + "/owner.pub"
	if stream, err := wrong.OpenSFTPStream(ctx); err == nil {
		stream.Close()
		t.Fatal("接受错误主机身份")
	}
	// 使用与 passive 相同的原始子系统流，测试不要求安装 FUSE。
	open := func() *sftp.Client {
		stream, err := target.OpenSFTPStream(ctx)
		if err != nil {
			t.Fatal(err)
		}
		client, err := sftp.NewClientPipe(stream, stream)
		if err != nil {
			stream.Close()
			t.Fatal(err)
		}
		t.Cleanup(func() { stream.Close() })
		file, err := client.Open("/data.txt")
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		buf := make([]byte, 3)
		if _, err := file.ReadAt(buf, 1); err != nil || string(buf) != "eed" {
			t.Fatal(string(buf), err)
		}
		return client
	}
	client := open()
	var finish func(bool)
	if *sshfsBinary != "" {
		finish = mountReverse(t, ctx, target)
	}
	if file, err := client.Create("/forbidden"); err == nil {
		file.Close()
		t.Fatal("允许写入")
	}
	if _, err := os.Stat(filepath.Join(f.workspace, "forbidden")); !os.IsNotExist(err) {
		t.Fatal("源目录被改变", err)
	}
	results := make(chan error, 2)
	for _, name := range []string{"一", "二"} {
		if err := os.Mkdir(filepath.Join(f.workspace, name), 0700); err != nil {
			t.Fatal(err)
		}
		go func() { _, err := client.ReadDir("/" + name); results <- err }()
	}
	nodeEntryRemote(t, f.a, read)
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	stop()
	if finish != nil {
		finish(true)
	}
	if _, err := client.Stat("/data.txt"); err == nil {
		t.Fatal("旧流仍可读")
	}
	stop = start()
	if stream, err := target.OpenSFTPStream(ctx); err == nil {
		stream.Close()
		t.Fatal("未授权仍可访问")
	}
	stop()
	start("node_entry_a")
	open().Close()
	if *sshfsBinary != "" {
		mountReverse(t, ctx, target)(false)
	}
}

// 挂载点不放进会递归清理的 Home，残留卷留给操作者核对。
func mountReverse(t *testing.T, ctx context.Context, target unimissh.ClientConfig) func(bool) {
	t.Helper()
	point, err := os.MkdirTemp("/tmp", "unimi-mounted-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Remove(point); err != nil {
			t.Error(err)
		}
	})
	h := (sftpdir.Directory{Target: target}).StartMount(ctx, *sshfsBinary, point)
	if err := h.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}
	t.Log(h.Status())
	if data, err := os.ReadFile(filepath.Join(point, "data.txt")); err != nil || string(data) != "seed" {
		t.Fatal("实挂读取", string(data), err)
	}
	if err := os.WriteFile(filepath.Join(point, "forbidden"), nil, 0600); !errors.Is(err, syscall.EROFS) {
		t.Fatal("实挂未返回只读错误", err)
	}
	return func(disconnect bool) {
		t.Helper()
		if disconnect {
			if err := h.Wait(); err == nil || h.Status().State != sshfs.Failed {
				t.Fatal("未报告断线", h.Status())
			}
		} else {
			file, err := os.Open(filepath.Join(point, "data.txt"))
			if err != nil {
				t.Fatal(err)
			}
			if err := h.Unmount(ctx); err == nil || h.Status().State != sshfs.Busy {
				file.Close()
				t.Fatal("未识别占用", err, h.Status())
			}
			t.Log(h.Status())
			file.Close()
			if err := h.Unmount(ctx); err != nil || h.Status().State != sshfs.Unmounted {
				t.Fatal("重试卸载", err, h.Status())
			}
		}
		t.Log(h.Status())
		if entries, err := os.ReadDir(point); err != nil || len(entries) != 0 {
			t.Fatal("挂载点未恢复", err)
		}
	}
}
