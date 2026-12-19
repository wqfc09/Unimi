package sandbox

import (
	"context"
	"io"
	"net"
	"sort"
	"sync"
	"time"
)

func linuxEgressEnvironment(source map[string]string, authority string) []string {
	env := make(map[string]string, len(source)+4)
	for key, value := range source {
		env[key] = value
	}
	for _, key := range []string{"NO_PROXY", "no_proxy", "ALL_PROXY", "all_proxy"} {
		delete(env, key)
	}
	for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
		env[key] = "http://" + authority
	}
	keys := make([]string, 0, len(env))
	for key := range env {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	result := make([]string, 0, len(env))
	for _, key := range keys {
		result = append(result, key+"="+env[key])
	}
	return result
}

type linuxEgressRelay struct {
	ctx         context.Context
	cancel      context.CancelFunc
	listener    net.Listener
	socket      string
	mu          sync.Mutex
	closed      bool
	connections map[net.Conn]bool
	done        chan struct{}
	workers     sync.WaitGroup
}

func newLinuxEgressRelay(socket string) (*linuxEgressRelay, error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	relay := &linuxEgressRelay{ctx: ctx, cancel: cancel, listener: listener, socket: socket, connections: map[net.Conn]bool{}, done: make(chan struct{})}
	go relay.serve()
	return relay, nil
}

func (relay *linuxEgressRelay) serve() {
	defer close(relay.done)
	for {
		client, err := relay.listener.Accept()
		if err != nil {
			return
		}
		if !relay.track(client) {
			return
		}
		relay.workers.Add(1)
		go relay.forward(client)
	}
}

func (relay *linuxEgressRelay) track(conn net.Conn) bool {
	relay.mu.Lock()
	defer relay.mu.Unlock()
	if relay.closed {
		conn.Close()
		return false
	}
	relay.connections[conn] = true
	return true
}

func (relay *linuxEgressRelay) release(conn net.Conn) {
	conn.Close()
	relay.mu.Lock()
	delete(relay.connections, conn)
	relay.mu.Unlock()
}

func (relay *linuxEgressRelay) forward(client net.Conn) {
	defer relay.workers.Done()
	defer relay.release(client)
	upstream, err := (&net.Dialer{Timeout: 30 * time.Second}).DialContext(relay.ctx, "unix", relay.socket)
	if err != nil {
		return
	}
	if !relay.track(upstream) {
		return
	}
	defer relay.release(upstream)
	done := make(chan error, 2)
	go func() {
		_, err := io.Copy(upstream, client)
		upstream.(*net.UnixConn).CloseWrite()
		done <- err
	}()
	go func() {
		_, err := io.Copy(client, upstream)
		client.(*net.TCPConn).CloseWrite()
		done <- err
	}()
	if err := <-done; err != nil {
		client.Close()
		upstream.Close()
	}
	<-done
}

func (relay *linuxEgressRelay) close() {
	relay.mu.Lock()
	relay.closed = true
	relay.cancel()
	connections := make([]net.Conn, 0, len(relay.connections))
	for conn := range relay.connections {
		connections = append(connections, conn)
	}
	relay.mu.Unlock()
	relay.listener.Close()
	for _, conn := range connections {
		conn.Close()
	}
	<-relay.done
	relay.workers.Wait()
}
