package app

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/pelletier/go-toml/v2"
	websocket "github.com/wqfc09/unimi/core/core/framing/ws"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/framing/httpjson"
	"github.com/wqfc09/unimi/internal/unimissh"
)

type terminalTarget struct{ node, workspace string }

type workspaceTerminals struct {
	targets  map[terminalTarget]unimissh.ClientConfig
	mu       sync.Mutex
	tickets  map[string]terminalTicket
	sessions map[string]*terminalSession
}

func loadWorkspaceTerminals(path string) (*workspaceTerminals, error) {
	if path == "" {
		return nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var cfg struct {
		Terminal []struct {
			Node      string `toml:"node"`
			Workspace string `toml:"workspace"`
			Address   string `toml:"address"`
			User      string `toml:"user"`
			Identity  string `toml:"identity_file"`
			HostKey   string `toml:"host_public_key_file"`
		} `toml:"terminal"`
	}
	if err := toml.NewDecoder(f).DisallowUnknownFields().Decode(&cfg); err != nil {
		return nil, err
	}
	m := &workspaceTerminals{targets: make(map[terminalTarget]unimissh.ClientConfig), tickets: make(map[string]terminalTicket), sessions: make(map[string]*terminalSession)}
	for _, v := range cfg.Terminal {
		if v.Node == "" || v.Workspace == "" || v.Address == "" || v.User == "" || !filepath.IsAbs(v.Identity) || !filepath.IsAbs(v.HostKey) || m.enabled(v.Node, v.Workspace) {
			return nil, errors.New("终端目标重复、缺少配置或密钥路径不是绝对路径")
		}
		m.targets[terminalTarget{v.Node, v.Workspace}] = unimissh.ClientConfig{Address: v.Address, User: v.User, IdentityFile: v.Identity, HostPublicKeyFile: v.HostKey}
	}
	if len(m.targets) == 0 {
		return nil, errors.New("终端配置缺少 [[terminal]]")
	}
	return m, nil
}

func (m *workspaceTerminals) enabled(node, workspace string) bool {
	if m == nil {
		return false
	}
	_, ok := m.targets[terminalTarget{node, workspace}]
	return ok
}

type terminalTicket struct {
	target         terminalTarget
	owner, session string
	resume         bool
	cols, rows     int
	expires        time.Time
}

func (c *clientFace) terminalAllowed(ctx context.Context, target terminalTarget) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return c.workspaceCall(ctx, target.node, target.workspace, op.Request{Name: "fs.stat", Args: json.RawMessage(`{"path":"."}`)}).Err == nil
}

func (c *clientFace) workspaceTerminalTicket(w http.ResponseWriter, r *http.Request) {
	ctx, ok := c.workspaceOwner(w, r, op.RiskExec)
	if !ok {
		return
	}
	var in struct {
		Node, Workspace, Session string
		Cols, Rows               int
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&in) != nil || decoder.Decode(new(any)) != io.EOF || in.Cols < 1 || in.Rows < 1 || in.Cols > 65535 || in.Rows > 65535 {
		httpjson.WriteResult(w, op.Result{Err: errs.New(errs.InvalidInput, "invalid_terminal", "终端请求无效")}, httpjson.StatusAlwaysOK)
		return
	}
	m := c.terminals
	t := terminalTicket{target: terminalTarget{in.Node, in.Workspace}, owner: authz.Identity(ctx).TokenHash, session: in.Session, resume: in.Session != "", cols: in.Cols, rows: in.Rows, expires: time.Now().Add(30 * time.Second)}
	if t.owner == "" || !m.enabled(in.Node, in.Workspace) || !c.terminalAllowed(ctx, t.target) {
		httpjson.WriteResult(w, op.Result{Err: errs.New(errs.PermissionDenied, "terminal_denied", "终端未授权或工作区不可用")}, httpjson.StatusAlwaysOK)
		return
	}
	m.mu.Lock()
	if t.resume {
		s := m.sessions[t.session]
		if s == nil || s.owner != t.owner || s.target != t.target || s.ctx.Err() != nil {
			m.mu.Unlock()
			httpjson.WriteResult(w, op.Result{Err: errs.New(errs.NotFound, "terminal_expired", "终端会话已失效")}, httpjson.StatusAlwaysOK)
			return
		}
	} else {
		t.session = rand.Text()
	}
	key := rand.Text()
	m.tickets[key] = t
	m.mu.Unlock()
	time.AfterFunc(time.Until(t.expires), func() { m.mu.Lock(); delete(m.tickets, key); m.mu.Unlock() })
	httpjson.WriteResult(w, op.Result{Data: map[string]string{"ticket": key, "session": t.session}}, httpjson.StatusAlwaysOK)
}

func (c *clientFace) workspaceTerminalWS(w http.ResponseWriter, r *http.Request) {
	ctx, ok := c.workspaceOwner(w, r, op.RiskExec)
	if !ok {
		return
	}
	if r.Header.Get("Origin") == "" || !c.sameOrigin(r) {
		http.Error(w, "禁止跨站连接", http.StatusForbidden)
		return
	}
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer ws.CloseNow()
	ws.SetReadLimit(64 << 10)
	first, cancel := context.WithTimeout(ctx, 5*time.Second)
	kind, payload, err := ws.Read(first)
	cancel()
	var message struct{ Ticket string }
	if err != nil || kind != websocket.MessageText || json.Unmarshal(payload, &message) != nil {
		return
	}
	m := c.terminals
	m.mu.Lock()
	t, ok := m.tickets[message.Ticket]
	delete(m.tickets, message.Ticket)
	m.mu.Unlock()
	if !ok || t.owner != authz.Identity(ctx).TokenHash || !time.Now().Before(t.expires) || !c.terminalAllowed(ctx, t.target) {
		ws.Close(websocket.StatusPolicyViolation, "票据已失效")
		return
	}
	s := c.attachTerminal(ctx, t)
	if s == nil {
		ws.Close(websocket.StatusPolicyViolation, "终端不可用")
		return
	}
	defer m.detach(s)
	if err := ws.Write(s.ctx, websocket.MessageText, []byte(`{"ready":true}`)); err != nil {
		return
	}
	s.bridge(ws)
}
