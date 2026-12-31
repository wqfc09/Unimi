package sshfs

import (
	"context"
	"errors"
	"sync"
)

type State string

const (
	Starting     State = "starting"
	Ready        State = "ready"
	Stopping     State = "stopping"
	Busy         State = "busy"
	Disconnected State = "disconnected"
	Failed       State = "failed"
	Unmounted    State = "unmounted"
)

type Status struct {
	State                       State
	Mountpoint, Backend, Source string
	LastError                   error
}

// Handle 管理单次挂载。状态变化时唤醒所有等待者，结束后保留最终结果。
type Handle struct {
	mu      sync.Mutex
	status  Status
	changed chan struct{}
	done    chan struct{}
	retry   chan struct{}
	cancel  context.CancelFunc
}

func launch(parent context.Context, point, backend, source string, run func(context.Context, *Handle) error) *Handle {
	ctx, cancel := context.WithCancel(parent)
	h := &Handle{
		status:  Status{State: Starting, Mountpoint: point, Backend: backend, Source: source},
		changed: make(chan struct{}), done: make(chan struct{}),
		retry: make(chan struct{}, 1), cancel: cancel,
	}
	go func() {
		defer cancel()
		err := run(ctx, h)
		state := Unmounted
		if err != nil {
			state = Failed
		}
		h.set(state, err)
		close(h.done)
	}()
	return h
}

func (h *Handle) set(s State, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.status.State == Stopping && s == Ready {
		return
	}
	h.status.State, h.status.LastError = s, err
	close(h.changed)
	h.changed = make(chan struct{})
}

func (h *Handle) Status() Status {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.status
}

func (h *Handle) Wait() error {
	<-h.done
	return h.Status().LastError
}

func (h *Handle) WaitReady(ctx context.Context) error {
	h.mu.Lock()
	for h.status.State == Starting {
		ch := h.changed
		h.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
		h.mu.Lock()
	}
	defer h.mu.Unlock()
	if h.status.State == Ready {
		return nil
	}
	if h.status.LastError != nil {
		return h.status.LastError
	}
	return errors.New("挂载已停止")
}

// Unmount 请求正常卸载。若占用则返回故障，释放后可再次调用；等待超时不强卸载。
func (h *Handle) Unmount(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	h.mu.Lock()
	switch h.status.State {
	case Busy:
		h.status.State = Stopping
		select {
		case h.retry <- struct{}{}:
		default:
		}
	case Starting, Ready:
		h.status.State = Stopping
		close(h.changed)
		h.changed = make(chan struct{})
		h.cancel()
	}
	for {
		switch h.status.State {
		case Busy, Failed, Unmounted:
			err := h.status.LastError
			h.mu.Unlock()
			return err
		}
		ch := h.changed
		h.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
		h.mu.Lock()
	}
}
