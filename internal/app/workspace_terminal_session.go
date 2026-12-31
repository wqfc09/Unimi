package app

import (
	"context"
	"encoding/json"
	"time"

	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
	websocket "github.com/wqfc09/unimi/core/core/framing/ws"
	"github.com/wqfc09/unimi/internal/unimissh"
)

type terminalSession struct {
	terminalTicket
	ctx    context.Context
	cancel context.CancelFunc
	term   *unimissh.Terminal
	output chan []byte
	// 仅在 workspaceTerminals.mu 下读写。nil 表示已有浏览器连接。
	expiry *time.Timer
}

func (c *clientFace) attachTerminal(ctx context.Context, t terminalTicket) *terminalSession {
	m := c.terminals
	if t.resume {
		m.mu.Lock()
		s := m.sessions[t.session]
		if s == nil || s.owner != t.owner || s.target != t.target || s.ctx.Err() != nil || s.expiry == nil || !s.expiry.Stop() {
			m.mu.Unlock()
			return nil
		}
		s.expiry = nil
		m.mu.Unlock()
		if s.term.Resize(t.cols, t.rows) != nil {
			s.cancel()
			return nil
		}
		return s
	}
	// 浏览器网络断开时保留 SSH；仅保留已认证身份，不保留请求与原始 cookie。
	lifetime, cancel := context.WithCancel(authz.WithPrincipal(context.Background(), authz.Identity(ctx)))
	s := &terminalSession{terminalTicket: t, ctx: lifetime, cancel: cancel, output: make(chan []byte)}
	connectTimeout := time.AfterFunc(15*time.Second, cancel)
	term, err := m.targets[t.target].OpenTerminal(lifetime, t.cols, t.rows)
	connectTimeout.Stop()
	if err != nil {
		cancel()
		return nil
	}
	s.term = term
	m.mu.Lock()
	m.sessions[t.session] = s
	m.mu.Unlock()
	go s.readOutput()
	go c.watchTerminal(s)
	return s
}

func (m *workspaceTerminals) detach(s *terminalSession) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s.ctx.Err() == nil {
		s.expiry = time.AfterFunc(time.Minute, s.cancel)
	}
}

func (c *clientFace) watchTerminal(s *terminalSession) {
	defer func() {
		s.cancel()
		s.term.Close()
		c.terminals.mu.Lock()
		delete(c.terminals.sessions, s.session)
		c.terminals.mu.Unlock()
	}()
	policy := authz.NewScopedPolicy(c.tokens, authz.LocalPolicy{})
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-c.closing:
			return
		case <-tick.C:
			if policy.Check(s.ctx, authz.Request{Node: c.node, Operation: "workspace.terminal", Risk: op.RiskExec}) != nil || !c.terminalAllowed(s.ctx, s.target) {
				return
			}
		}
	}
}

func (s *terminalSession) readOutput() {
	defer close(s.output)
	for {
		buf := make([]byte, 16<<10)
		n, err := s.term.Read(buf)
		if n > 0 {
			select {
			case s.output <- buf[:n]:
			case <-s.ctx.Done():
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func (s *terminalSession) bridge(ws *websocket.Conn) {
	ctx, cancel := context.WithCancel(s.ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer cancel()
		for {
			select {
			case <-ctx.Done():
				return
			case chunk, ok := <-s.output:
				if !ok {
					s.cancel()
					return
				}
				write, stop := context.WithTimeout(ctx, 10*time.Second)
				err := ws.Write(write, websocket.MessageBinary, chunk)
				stop()
				if err != nil {
					return
				}
			}
		}
	}()
	defer func() { cancel(); <-done }()
	for {
		kind, data, err := ws.Read(ctx)
		if err != nil {
			return
		}
		if kind == websocket.MessageBinary {
			if _, err := s.term.Write(data); err != nil {
				s.cancel()
				return
			}
			continue
		}
		var msg struct {
			Cols, Rows int
			Close      bool
		}
		if json.Unmarshal(data, &msg) != nil || msg.Close || s.term.Resize(msg.Cols, msg.Rows) != nil {
			s.cancel()
			return
		}
	}
}
