package peer

import (
	"bytes"
	"context"
	"io"
	"net"
	"testing"
	"time"
)

func TestSSHReversePeerIsolation(t *testing.T) {
	mac, hk := setupChannel(t, "mac"), setupChannel(t, "hk")
	trustChannels(t, mac, hk)
	hk.hub.EnableSSH(nil)
	_, link := connectChannel(t, mac, hk)
	local, other := net.Pipe()
	defer other.Close()
	if link.BridgeSSH(local) == nil {
		t.Fatal("未协商即允许连接")
	}
	mac.hub.EnableSSH(func(ctx context.Context, node string) (net.Conn, error) {
		if node != hk.card.Node {
			t.Errorf("来源错误 %s", node)
		}
		a, b := net.Pipe()
		go func() { defer b.Close(); io.Copy(b, b) }()
		return a, nil
	})
	outbound, inbound := connectChannel(t, mac, hk)
	denied, d := net.Pipe()
	defer d.Close()
	d.SetDeadline(time.Now().Add(3 * time.Second))
	if err := outbound.BridgeSSH(denied); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("禁止反向开放: %v", err)
	}
	var clients []net.Conn
	for i := range 2 {
		socket, client := net.Pipe()
		defer client.Close()
		client.SetDeadline(time.Now().Add(5 * time.Second))
		if err := inbound.BridgeSSH(socket); err != nil {
			t.Fatal(err)
		}
		clients = append(clients, client)
		data := bytes.Repeat([]byte{byte(i), 0, 255}, 32000)
		got := make([]byte, len(data))
		go func() { client.Write(data) }()
		if _, err := io.ReadFull(client, got); err != nil || !bytes.Equal(got, data) {
			t.Fatal("流内容不一致", err)
		}
	}
	outbound.Close()
	for _, client := range clients {
		if _, err := client.Read(make([]byte, 1)); err != io.EOF {
			t.Fatal("断线仍保留 SSH", err)
		}
	}
}
