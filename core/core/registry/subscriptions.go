package registry

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/obs"
)

type subscription struct {
	plugin string
	target string
}

// DeliverEvents 投递一批本机 outbox 事件；每个插件使用独立游标和幂等键。
// 订阅处理失败会保留事件，其他插件仍会继续尝试。
func (r *Registry) DeliverEvents(ctx context.Context, limit int) (int, error) {
	if limit <= 0 {
		return 0, errors.New("event delivery limit must be positive")
	}
	return r.state.DeliverPending(ctx, limit, func(ctx context.Context, e event.Event) error {
		subs := r.subscriptions(e.Type)
		if len(subs) == 0 {
			return nil
		}
		payload, err := json.Marshal(e)
		if err != nil {
			return err
		}
		parent := e.Op
		if parent == "" {
			parent = ids.OpID("op_event_" + strings.TrimPrefix(string(e.ID), "ev_"))
		}
		var failures []error
		for _, sub := range subs {
			principal := authz.Principal{
				ID:           "plugin:" + sub.plugin,
				Client:       "plugin:" + sub.plugin,
				Access:       authz.Access{Owner: true},
				SystemPlugin: sub.plugin,
			}
			callCtx := authz.WithPrincipal(ctx, principal)
			callCtx = obs.WithParent(callCtx, parent)
			consumer := "plugin:" + sub.plugin
			if err := r.state.MarkReceived(ctx, consumer, e.Node, e.Resource, e.Seq); err != nil {
				failures = append(failures, err)
				continue
			}
			result := r.dispatch.Call(callCtx, op.Request{Name: sub.target, Args: payload, IdempotencyKey: string(e.ID) + "@" + sub.plugin})
			if result.Err != nil {
				failures = append(failures, result.Err)
				continue
			}
			if err := r.state.MarkApplied(ctx, consumer, e.Node, e.Resource, e.Seq); err != nil {
				failures = append(failures, err)
			}
		}
		return errors.Join(failures...)
	})
}

func (r *Registry) subscriptions(typ string) []subscription {
	r.mu.RLock()
	defer r.mu.RUnlock()
	seen := map[string]bool{}
	var result []subscription
	for _, id := range r.order {
		item := r.loaded[id]
		if item == nil {
			continue
		}
		for pattern, target := range item.host.manifest.Subscribes {
			if event.SubscriptionMatches(pattern, typ) && !seen[id+"\x00"+target] {
				seen[id+"\x00"+target] = true
				result = append(result, subscription{plugin: id, target: target})
			}
		}
	}
	return result
}

// RunEventDelivery 持续驱动本机订阅；取消上下文后立即退出。
func (r *Registry) RunEventDelivery(ctx context.Context) {
	for {
		_, err := r.DeliverEvents(ctx, 100)
		if ctx.Err() != nil {
			return
		}
		delay := 50 * time.Millisecond
		if err != nil {
			delay = 250 * time.Millisecond
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
