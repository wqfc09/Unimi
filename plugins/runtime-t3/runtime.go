// Package runtimet3 通过沙箱提供的 NDJSON 连接代理统一的 agent.runtime@1。
package runtimet3

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/extproto"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/roles/runtime"
)

const T3Commit = "a09aef3287d29f74e2270fae05ab0cef8202cfa1"
const maxFrame = 1024 * 1024

type response struct {
	JSONRPC string             `json:"jsonrpc"`
	ID      json.RawMessage    `json:"id"`
	Result  json.RawMessage    `json:"result"`
	Error   *extproto.RPCError `json:"error"`
	Method  string             `json:"method"`
	Params  json.RawMessage    `json:"params"`
}
type reply struct {
	data json.RawMessage
	err  error
}

// Client 持有一个现成沙箱连接；此包不会启动 Node、Pi 或任何宿主进程。
type Client struct {
	conn       net.Conn
	mu         sync.Mutex
	writeMu    sync.Mutex
	next       uint64
	requests   map[string]chan reply
	operations map[ids.OpID]chan reply
	done       chan struct{}
	closeOnce  sync.Once
	info       runtime.Info
}

var _ runtime.Runtime = (*Client)(nil)

// New 在已连接 socket 上校验令牌、契约和固定 T3 来源；失败即关闭该连接。
func New(ctx context.Context, conn net.Conn, token string) (*Client, error) {
	if token == "" {
		conn.Close()
		return nil, errs.New(errs.InvalidInput, "token_required", "沙箱握手令牌不能为空")
	}
	c := &Client{conn: conn, requests: make(map[string]chan reply), operations: make(map[ids.OpID]chan reply), done: make(chan struct{})}
	go c.readLoop()
	var handshake extproto.HandshakeResult
	err := c.request(ctx, extproto.Handshake, extproto.HandshakeParams{Contract: "1", HostVersion: "0.1.0", Config: json.RawMessage(mustJSON(map[string]string{"token": token}))}, &handshake)
	if err == nil && (handshake.Manifest.Contract != "1" || handshake.Manifest.ID != "runtime-t3" || handshake.Bridge == nil || handshake.Bridge.T3Commit != T3Commit) {
		err = errs.New(errs.Precondition, "bridge_mismatch", "运行时桥接契约或 T3 来源不匹配")
	}
	if err == nil {
		if len(handshake.Bridge.Drivers) > 1 {
			err = errs.New(errs.Precondition, "driver_metadata_invalid", "单个运行时实例只能绑定一个已加载的 T3 driver")
		} else {
			c.info = runtime.Info{Name: handshake.Manifest.ID, Version: handshake.Bridge.Version}
			for driver, metadata := range handshake.Bridge.Drivers {
				if driver == "" || metadata.SDKVersion == "" {
					err = errs.New(errs.Precondition, "driver_metadata_invalid", "已加载 driver 缺少名称或 SDK 版本")
					break
				}
				c.info.Caps = metadata.Caps
			}
		}
	}
	if err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

// Close 只关闭代理连接；沙箱 worker 的生命周期由沙箱服务管理。
func (c *Client) Close() error { c.closeOnce.Do(func() { close(c.done); c.conn.Close() }); return nil }
func (c *Client) disconnected(write bool) error {
	if write {
		e := errs.New(errs.UnknownOutcome, "runtime_connection_lost", "运行时连接已断开，操作结果未知")
		e.SideEffect = errs.SideEffectPossible
		return e
	}
	return errs.New(errs.Unavailable, "runtime_connection_lost", "运行时连接已断开")
}
func (c *Client) send(ctx context.Context, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(data)+1 > maxFrame {
		return errs.New(errs.InvalidInput, "frame_too_large", "运行时消息超过 1 MiB")
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	deadline := time.Now().Add(5 * time.Second)
	if requested, ok := ctx.Deadline(); ok && requested.Before(deadline) {
		deadline = requested
	}
	if err := c.conn.SetWriteDeadline(deadline); err != nil {
		return c.disconnected(true)
	}
	defer c.conn.SetWriteDeadline(time.Time{})
	data = append(data, '\n')
	for len(data) > 0 {
		n, err := c.conn.Write(data)
		if err != nil {
			c.Close()
			return c.disconnected(true)
		}
		data = data[n:]
	}
	return nil
}
func (c *Client) request(ctx context.Context, method string, params any, out any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	c.next++
	key := strconv.FormatUint(c.next, 10)
	ch := make(chan reply, 1)
	c.requests[key] = ch
	c.mu.Unlock()
	defer func() { c.mu.Lock(); delete(c.requests, key); c.mu.Unlock() }()
	if err := c.send(ctx, extproto.Request{JSONRPC: extproto.Version, ID: mustJSON(key), Method: method, Params: mustJSON(params)}); err != nil {
		return err
	}
	select {
	case r := <-ch:
		if r.err != nil {
			return r.err
		}
		if out == nil {
			return nil
		}
		return json.Unmarshal(r.data, out)
	case <-ctx.Done():
		return ctx.Err()
	case <-c.done:
		return c.disconnected(false)
	}
}
func (c *Client) readLoop() {
	defer c.Close()
	scanner := bufio.NewScanner(c.conn)
	scanner.Buffer(make([]byte, 64*1024), maxFrame)
	for scanner.Scan() {
		var r response
		if json.Unmarshal(scanner.Bytes(), &r) != nil || r.JSONRPC != extproto.Version {
			return
		}
		if r.Method == extproto.HostResult {
			var result extproto.HostResultParams
			if json.Unmarshal(r.Params, &result) != nil || result.Op == "" || (result.OK && result.Error != nil) || (!result.OK && result.Error == nil) {
				return
			}
			var err error
			if result.Error != nil {
				p := result.Error
				e := errs.New(p.Code, p.Reason, p.Message)
				e.SideEffect = p.SideEffect
				e.Retryable = p.Retryable
				e.Details = p.Details
				err = e
			}
			c.mu.Lock()
			ch := c.operations[result.Op]
			c.mu.Unlock()
			if ch != nil {
				select {
				case ch <- reply{result.Data, err}:
				default:
				}
			}
			continue
		}
		var key string
		if json.Unmarshal(r.ID, &key) != nil || ((r.Error == nil) == (len(r.Result) == 0)) {
			return
		}
		c.mu.Lock()
		ch := c.requests[key]
		c.mu.Unlock()
		if ch == nil {
			continue
		}
		var err error
		if r.Error != nil {
			err = errs.New(errs.Precondition, "runtime_protocol_rejected", r.Error.Message)
		}
		select {
		case ch <- reply{r.Result, err}:
		default:
		}
	}
}
func (c *Client) call(ctx context.Context, name string, args any, out any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	operation := ids.NewOp()
	ch := make(chan reply, 1)
	c.mu.Lock()
	c.operations[operation] = ch
	c.mu.Unlock()
	defer func() { c.mu.Lock(); delete(c.operations, operation); c.mu.Unlock() }()
	params := extproto.InvokeParams{Op: operation, Name: name, Args: mustJSON(args)}
	if deadline, ok := ctx.Deadline(); ok {
		params.Deadline = deadline
	}
	var accepted extproto.InvokeResult
	if err := c.request(ctx, extproto.Invoke, params, &accepted); err != nil {
		if ctx.Err() != nil {
			c.cancelOperation(operation)
		}
		return c.callError(err, name)
	}
	if !accepted.Accepted {
		return errs.New(errs.Precondition, "runtime_not_accepted", "运行时拒绝操作")
	}
	select {
	case r := <-ch:
		if r.err != nil {
			return r.err
		}
		if out == nil {
			return nil
		}
		return json.Unmarshal(r.data, out)
	case <-ctx.Done():
		c.cancelOperation(operation)
		return c.callError(ctx.Err(), name)
	case <-c.done:
		return c.disconnected(isWrite(name))
	}
}

func (c *Client) cancelOperation(operation ids.OpID) {
	go func() {
		cancelCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		// 调用方已收到取消/结果未知；取消应答不能证明 Agent 回合已停止。
		_ = c.request(cancelCtx, extproto.Cancel, extproto.CancelParams{Op: operation}, nil)
	}()
}
func isWrite(name string) bool {
	switch name {
	case "runtime.info", "runtime.probe", "runtime.events", "runtime.inspect", "runtime.read_thread":
		return false
	}
	return true
}
func (c *Client) callError(err error, name string) error {
	var domain *errs.Error
	if errors.As(err, &domain) {
		if !isWrite(name) && domain.Code == errs.UnknownOutcome {
			return c.disconnected(false)
		}
		if isWrite(name) && domain.Code == errs.Unavailable {
			return c.disconnected(true)
		}
		return err
	}
	if isWrite(name) {
		return c.disconnected(true)
	}
	if errors.Is(err, context.Canceled) {
		return errs.New(errs.Cancelled, "request_cancelled", "运行时查询已取消")
	}
	return errs.Wrap(err, errs.Unavailable, "runtime_query_failed", "运行时查询失败")
}

func (c *Client) Info() runtime.Info { return c.info }
func (c *Client) Probe(ctx context.Context) (v runtime.Status, e error) {
	e = c.call(ctx, "runtime.probe", struct{}{}, &v)
	return
}
func (c *Client) StartThread(ctx context.Context, spec runtime.ThreadSpec) (v runtime.ThreadRef, e error) {
	e = c.call(ctx, "runtime.start_thread", map[string]any{"spec": spec}, &v)
	return
}
func (c *Client) ResumeThread(ctx context.Context, ref runtime.ThreadRef) (v runtime.ThreadRef, e error) {
	e = c.call(ctx, "runtime.resume_thread", map[string]any{"ref": ref}, &v)
	return
}
func (c *Client) ReadThread(ctx context.Context, ref runtime.ThreadRef) (v runtime.ThreadSnapshot, e error) {
	e = c.call(ctx, "runtime.read_thread", map[string]any{"ref": ref}, &v)
	return
}
func (c *Client) ForkThread(ctx context.Context, ref runtime.ThreadRef, at *runtime.TurnRef) (v runtime.ThreadRef, e error) {
	e = c.call(ctx, "runtime.fork_thread", map[string]any{"ref": ref, "at": at}, &v)
	return
}
func (c *Client) RollbackThread(ctx context.Context, ref runtime.ThreadRef, to runtime.TurnRef) error {
	return c.call(ctx, "runtime.rollback_thread", map[string]any{"ref": ref, "to": to}, nil)
}
func (c *Client) EndThread(ctx context.Context, ref runtime.ThreadRef) error {
	return c.call(ctx, "runtime.end_thread", map[string]any{"ref": ref}, nil)
}
func (c *Client) StartTurn(ctx context.Context, ref runtime.ThreadRef, input runtime.TurnInput) (v runtime.TurnRef, e error) {
	e = c.call(ctx, "runtime.start_turn", map[string]any{"ref": ref, "input": input}, &v)
	return
}
func (c *Client) SteerTurn(ctx context.Context, turn runtime.TurnRef, message runtime.Message) error {
	return c.call(ctx, "runtime.steer_turn", map[string]any{"turn": turn, "message": message}, nil)
}
func (c *Client) InterruptTurn(ctx context.Context, turn runtime.TurnRef) error {
	return c.call(ctx, "runtime.interrupt_turn", map[string]any{"turn": turn}, nil)
}
func (c *Client) Respond(ctx context.Context, request runtime.RequestRef, answer runtime.Answer) error {
	return c.call(ctx, "runtime.respond", map[string]any{"request": request, "answer": answer}, nil)
}
func (c *Client) Inspect(ctx context.Context, ref runtime.ThreadRef) (v runtime.Observed, e error) {
	e = c.call(ctx, "runtime.inspect", map[string]any{"ref": ref}, &v)
	return
}
func (c *Client) ExportSession(ctx context.Context, ref runtime.ThreadRef, dst string) (v runtime.SessionMeta, e error) {
	e = c.call(ctx, "runtime.export_session", map[string]any{"ref": ref, "dst": dst}, &v)
	return
}
func (c *Client) ImportSession(ctx context.Context, src string, meta runtime.SessionMeta, workdir string) (v runtime.ThreadRef, e error) {
	e = c.call(ctx, "runtime.import_session", map[string]any{"src": src, "meta": meta, "workdir": workdir}, &v)
	return
}

// Events 先校验游标，再以有界长轮询传递事件；失联时关闭 channel，Inspect 将返回 unavailable。
func (c *Client) Events(ctx context.Context, ref runtime.ThreadRef, cursor string) (<-chan runtime.Event, error) {
	var first []runtime.Event
	if err := c.call(ctx, "runtime.events", map[string]any{"ref": ref, "cursor": cursor, "wait": false}, &first); err != nil {
		return nil, err
	}
	out := make(chan runtime.Event)
	go func() {
		defer close(out)
		batch := first
		for {
			for _, ev := range batch {
				select {
				case out <- ev:
					cursor = ev.Cursor
				case <-ctx.Done():
					return
				case <-c.done:
					return
				}
			}
			if err := c.call(ctx, "runtime.events", map[string]any{"ref": ref, "cursor": cursor}, &batch); err != nil {
				return
			}
		}
	}()
	return out, nil
}
