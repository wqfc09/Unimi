package app

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/core/face"
)

// 两端均使用同用户套接字。对端只能请求本机独立的 UnimiSSH，不能指定地址。
func (m *nodeChannels) bindSSH(home string, faces *face.Registry, from, to []string) error {
	if len(from)+len(to) == 0 {
		return nil
	}
	for _, nodes := range [][]string{from, to} {
		for i, node := range nodes {
			kind, _, err := ids.Parse(node)
			if err != nil || kind != ids.KindNode || node == m.node || strings.ContainsAny(node, "/\\") || slices.Contains(nodes[:i], node) {
				return errors.New("SSH 对端须为有效且不重复的其他节点")
			}
		}
	}
	m.hub.EnableSSH(func(ctx context.Context, node string) (net.Conn, error) {
		if !slices.Contains(from, node) || !m.accepts(ctx, node, "bulk") {
			return nil, errors.New("该节点未获准连接本机 SSH")
		}
		return (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, "unix", filepath.Join(home, "run", "unimissh.sock"))
	})
	for _, node := range to {
		if len(m.routes[node]) == 0 && !m.reverse[node] {
			return errors.New("SSH 目标缺少显式节点路由")
		}
		ln, err := faces.ListenUnix(m.ctx, face.SSH, filepath.Join(home, "run", "ssh-"+node+".sock"), "node-ssh")
		if err != nil {
			return err
		}
		m.workers.Add(1)
		go m.serveSSH(ln, node)
	}
	return nil
}

func (m *nodeChannels) serveSSH(ln net.Listener, node string) {
	defer m.workers.Done()
	defer ln.Close()
	stop := context.AfterFunc(m.ctx, func() { ln.Close() })
	defer stop()
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		if !m.begin() {
			conn.Close()
			return
		}
		go func() {
			defer m.workers.Done()
			ctx, cancel := context.WithTimeout(m.ctx, 10*time.Second)
			defer cancel()
			ch, err := m.connectionFor(ctx, node, "bulk")
			if err != nil {
				conn.Close()
				return
			}
			_ = ch.BridgeSSH(conn)
		}()
	}
}
