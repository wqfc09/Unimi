package app

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

func TestSSHPasswordSocketRejectsDescriptorWithoutCLI(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "ordinary-output")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	sockets, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	var endpoints []*net.UnixConn
	for _, socket := range sockets {
		raw := os.NewFile(uintptr(socket), "SSH test socket")
		conn, err := net.FileConn(raw)
		_ = raw.Close()
		if err != nil {
			t.Fatal(err)
		}
		endpoints = append(endpoints, conn.(*net.UnixConn))
		defer conn.Close()
	}
	server, client := endpoints[0], endpoints[1]
	done := make(chan struct{})
	go func() {
		defer close(done)
		(sshSecretDelivery{}).handle(context.Background(), server)
	}()
	if _, _, err := client.WriteMsgUnix([]byte{1}, unix.UnixRights(int(file.Fd())), nil); err != nil {
		t.Fatal(err)
	}
	if err := client.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	var reply sshSecretReply
	if err := json.NewDecoder(client).Decode(&reply); err != nil || reply.Delivered || reply.Error == nil || reply.Error.Reason != "ssh_password_pipe_required" {
		t.Fatalf("服务端错误接收普通 FD：%+v %v", reply, err)
	}
	<-done
	if info, err := file.Stat(); err != nil || info.Size() != 0 {
		t.Fatal("普通文件发生写入", err)
	}
}
