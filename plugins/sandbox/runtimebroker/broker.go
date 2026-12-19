// Package runtimebroker 认证沙箱 worker 后透明转发一个 Core 附件的字节流。
package runtimebroker

import (
	"bufio"
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
)

const (
	maxAuthenticationBytes = 4096
	authenticationTimeout  = 3 * time.Second
)

// State 只反映组件当前持有的连接，不代替 Core 的 extproto 握手或线程对账。
type State struct {
	Authenticating bool
	WorkerReady    bool
	Paired         bool
	Closed         bool
}

type authenticatedWorker struct {
	conn   *net.UnixConn
	reader *bufio.Reader
}

// Broker 拥有调用者提供的两个 listener；Close 会关闭它们与所有本次连接。
type Broker struct {
	coreListener   *net.UnixListener
	workerListener *net.UnixListener
	token          []byte
	mu             sync.Mutex
	serving        bool
	closed         bool
	pending        *net.UnixConn
	worker         *authenticatedWorker
	core           *net.UnixConn
	wg             sync.WaitGroup
	closeOnce      sync.Once
	stopped        chan struct{}
	failure        chan error
}

// New 要求调用者先建立受限 Unix listener，并提供至少 32 字节的随机 token。
// token 仅保存在内存；组件不选择路径、不改变目录或 socket 权限。
func New(core, worker *net.UnixListener, token string) (*Broker, error) {
	if core == nil || worker == nil || core == worker {
		return nil, fmt.Errorf("runtime broker requires two distinct Unix listeners")
	}
	if len(token) < 32 || len(token) > 2048 {
		return nil, fmt.Errorf("runtime broker token length must be between 32 and 2048 bytes")
	}
	return &Broker{coreListener: core, workerListener: worker, token: []byte(token), stopped: make(chan struct{}), failure: make(chan error, 1)}, nil
}

// State 返回只读快照；WorkerReady 时启动器才应尝试连接私有 Core 端。
func (b *Broker) State() State {
	b.mu.Lock()
	defer b.mu.Unlock()
	return State{Authenticating: b.pending != nil, WorkerReady: b.worker != nil && b.core == nil, Paired: b.core != nil, Closed: b.closed}
}

// Serve 仅调用一次；取消 context 会完整关闭组件后返回 context 的错误。
func (b *Broker) Serve(ctx context.Context) error {
	b.mu.Lock()
	if b.closed || b.serving {
		b.mu.Unlock()
		return fmt.Errorf("runtime broker is closed or already serving")
	}
	b.serving = true
	b.wg.Add(2)
	b.mu.Unlock()
	go b.acceptWorkers()
	go b.acceptCore()
	var err error
	select {
	case <-ctx.Done():
		err = ctx.Err()
	case err = <-b.failure:
	case <-b.stopped:
	}
	_ = b.Close()
	return err
}

// Close 等待 listener、认证和传输 goroutine 全部结束；不操作 worker 进程。
func (b *Broker) Close() error {
	b.closeOnce.Do(func() {
		b.mu.Lock()
		b.closed = true
		pending, worker, core := b.pending, b.worker, b.core
		b.pending, b.worker, b.core = nil, nil, nil
		close(b.stopped)
		b.mu.Unlock()
		_ = b.coreListener.Close()
		_ = b.workerListener.Close()
		if pending != nil {
			_ = pending.Close()
		}
		if worker != nil {
			_ = worker.conn.Close()
		}
		if core != nil {
			_ = core.Close()
		}
	})
	b.wg.Wait()
	return nil
}

func (b *Broker) acceptWorkers() {
	defer b.wg.Done()
	for {
		conn, err := b.workerListener.AcceptUnix()
		if err != nil {
			b.acceptFailed(err)
			return
		}
		b.mu.Lock()
		if b.closed || b.pending != nil || b.worker != nil {
			b.mu.Unlock()
			_ = conn.Close()
			continue
		}
		b.pending = conn
		b.wg.Add(1)
		b.mu.Unlock()
		go b.authenticate(conn)
	}
}

func (b *Broker) authenticate(conn *net.UnixConn) {
	defer b.wg.Done()
	defer func() {
		b.mu.Lock()
		if b.pending == conn {
			b.pending = nil
			_ = conn.Close()
		}
		b.mu.Unlock()
	}()
	_ = conn.SetDeadline(time.Now().Add(authenticationTimeout))
	reader := bufio.NewReaderSize(conn, maxAuthenticationBytes)
	line, err := reader.ReadSlice('\n')
	var preface struct {
		Token string `json:"token"`
	}
	if err == nil {
		decoder := json.NewDecoder(bytes.NewReader(line))
		decoder.DisallowUnknownFields()
		err = decoder.Decode(&preface)
		if err == nil {
			var extra any
			if decoder.Decode(&extra) != io.EOF {
				err = fmt.Errorf("invalid authentication frame")
			}
		}
	}
	if err != nil || subtle.ConstantTimeCompare([]byte(preface.Token), b.token) != 1 {
		_, _ = io.WriteString(conn, "{\"ok\":false}\n")
		return
	}
	if _, err := io.WriteString(conn, "{\"ok\":true}\n"); err != nil {
		return
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return
	}
	b.mu.Lock()
	if !b.closed {
		b.pending = nil
		b.worker = &authenticatedWorker{conn: conn, reader: reader}
	}
	b.mu.Unlock()
}

func (b *Broker) acceptCore() {
	defer b.wg.Done()
	for {
		conn, err := b.coreListener.AcceptUnix()
		if err != nil {
			b.acceptFailed(err)
			return
		}
		b.mu.Lock()
		if b.closed || b.worker == nil || b.core != nil {
			b.mu.Unlock()
			_ = conn.Close()
			continue
		}
		b.core = conn
		worker := b.worker
		b.wg.Add(1)
		b.mu.Unlock()
		go b.relay(conn, worker)
	}
}

func (b *Broker) relay(core *net.UnixConn, worker *authenticatedWorker) {
	defer b.wg.Done()
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(core, worker.reader); done <- struct{}{} }()
	go func() { _, _ = io.Copy(worker.conn, core); done <- struct{}{} }()
	<-done
	_ = core.Close()
	_ = worker.conn.Close()
	<-done
	b.mu.Lock()
	b.core, b.worker = nil, nil
	b.mu.Unlock()
}

func (b *Broker) acceptFailed(err error) {
	b.mu.Lock()
	closed := b.closed
	b.mu.Unlock()
	if closed {
		return
	}
	select {
	case b.failure <- fmt.Errorf("runtime broker listener failed: %w", err):
	default:
	}
}
