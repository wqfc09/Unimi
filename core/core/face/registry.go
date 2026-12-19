package face

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"sync"
)

// Listener 是诊断用的监听记录：面、地址、帧格式与归属。
type Listener struct {
	Face     Name      `json:"face"`
	Network  string    `json:"network"`
	Address  string    `json:"address"`
	Owner    string    `json:"owner"`
	Framings []Framing `json:"framings"`
}

// Registry 是本节点全部监听的唯一来源。
type Registry struct {
	mu    sync.Mutex
	next  int
	items map[int]Listener
}

// NewRegistry 创建空注册表。
func NewRegistry() *Registry { return &Registry{items: map[int]Listener{}} }

// List 返回当前仍打开的监听，按登记顺序排列。
func (r *Registry) List() []Listener {
	r.mu.Lock()
	defer r.mu.Unlock()
	keys := make([]int, 0, len(r.items))
	for key := range r.items {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	out := make([]Listener, 0, len(keys))
	for _, key := range keys {
		item := r.items[key]
		item.Framings = slices.Clone(item.Framings)
		out = append(out, item)
	}
	return out
}

func (r *Registry) add(item Listener) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.next++
	r.items[r.next] = item
	return r.next
}

func (r *Registry) remove(key int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.items, key)
}

// ListenTCP 为某个面打开 TCP 监听并登记；关闭监听即注销。
func (r *Registry) ListenTCP(ctx context.Context, face Name, address, owner string) (net.Listener, error) {
	if _, ok := allowed[face]; !ok {
		return nil, fmt.Errorf("face %q 未登记", face)
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", address)
	if err != nil {
		return nil, err
	}
	key := r.add(Listener{Face: face, Network: "tcp", Address: listener.Addr().String(), Owner: owner, Framings: Allowed(face)})
	return &tracked{Listener: listener, done: func() { r.remove(key) }}, nil
}

// ListenUnix 打开仅限本用户的 Unix socket：清理残留 socket、权限 0600，
// 并在 Accept 时核对对端 uid 与本进程相同（SO_PEERCRED / getpeereid）。
func (r *Registry) ListenUnix(ctx context.Context, face Name, path, owner string, framings ...Framing) (net.Listener, error) {
	if _, ok := allowed[face]; !ok {
		return nil, fmt.Errorf("face %q 未登记", face)
	}
	if len(framings) == 0 {
		framings = Allowed(face)
	}
	for _, framing := range framings {
		if err := Check(face, framing); err != nil {
			return nil, err
		}
	}
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("socket path is occupied by a non-socket file")
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0600); err != nil {
		return nil, errors.Join(err, listener.Close())
	}
	key := r.add(Listener{Face: face, Network: "unix", Address: path, Owner: owner, Framings: slices.Clone(framings)})
	return &tracked{Listener: &sameUser{Listener: listener, uid: os.Getuid()}, done: func() { r.remove(key) }}, nil
}

type tracked struct {
	net.Listener
	once sync.Once
	done func()
}

func (t *tracked) Close() error {
	t.once.Do(t.done)
	return t.Listener.Close()
}

// sameUser 丢弃对端 uid 与本进程不同的连接；无法取得 uid 的连接同样丢弃。
type sameUser struct {
	net.Listener
	uid int
}

func (s *sameUser) Accept() (net.Conn, error) {
	for {
		conn, err := s.Listener.Accept()
		if err != nil {
			return nil, err
		}
		unixConn, ok := conn.(*net.UnixConn)
		if !ok {
			_ = conn.Close()
			continue
		}
		uid, err := peerUID(unixConn)
		if err != nil || uid != s.uid {
			_ = conn.Close()
			continue
		}
		return conn, nil
	}
}
