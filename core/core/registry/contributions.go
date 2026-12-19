package registry

import (
	"context"
	"encoding/json"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/manifest"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/obs"
)

// ContributionTimeout is the per-operation budget for a lifecycle callback.
// A slow or failed callback is deliberately isolated from the surrounding
// operation; callers should continue with the original action.
const ContributionTimeout = 2 * time.Second

type contribution struct {
	plugin string
	target string
}

// Contribute invokes the callbacks declared for one Core-owned lifecycle
// point. Plugins and operations are visited in registry load order, and each
// lifecycle moment adopts at most the first two declarations globally.
// Every result is returned so the fixed moment can merge successful values or
// record skipped failures without changing the original operation outcome.
func (r *Registry) Contribute(ctx context.Context, point string, args any) []host.ContributionResult {
	if !manifest.ValidContributionPoint(point) || r.dispatch == nil {
		return nil
	}
	payload, err := contributionArgs(args)
	if err != nil {
		return []host.ContributionResult{{Operation: "", Err: errsInvalidContribution(err)}}
	}
	parent := obs.Context(ctx).Op
	if parent == "" {
		// A standalone lifecycle call still needs an internal parent marker. Real
		// fixed moments are entered from a recorded operation and preserve it.
		parent = ids.NewOp()
	}
	items := r.contributions(point)
	if len(items) > 2 {
		items = items[:2]
	}
	var results []host.ContributionResult
	for _, item := range items {
		principal := authz.Principal{
			ID:           "plugin:" + item.plugin,
			Client:       "plugin:" + item.plugin,
			Access:       authz.Access{Owner: true},
			SystemPlugin: item.plugin,
		}
		callCtx, cancel := context.WithTimeout(ctx, ContributionTimeout)
		callCtx = authz.WithPrincipal(callCtx, principal)
		callCtx = obs.WithParent(callCtx, parent)
		result := r.dispatch.Call(callCtx, op.Request{
			Name:           item.target,
			Args:           payload,
			IdempotencyKey: "contribution:" + point + ":" + string(parent) + ":" + item.plugin + ":" + item.target,
		})
		cancel()
		results = append(results, host.ContributionResult{Plugin: item.plugin, Operation: item.target, Data: result.Data, Err: result.Err})
	}
	return results
}

func contributionArgs(args any) (json.RawMessage, error) {
	if args == nil {
		return json.RawMessage(`{}`), nil
	}
	if raw, ok := args.(json.RawMessage); ok {
		if len(raw) == 0 {
			return json.RawMessage(`{}`), nil
		}
		return raw, nil
	}
	data, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	return data, nil
}

func (r *Registry) contributions(point string) []contribution {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var result []contribution
	for _, id := range r.order {
		item := r.loaded[id]
		if item == nil {
			continue
		}
		for _, target := range item.host.manifest.Contributes[point] {
			result = append(result, contribution{plugin: id, target: target})
		}
	}
	return result
}

// errsInvalidContribution keeps argument encoding failures in the same
// structured result channel as callback errors without changing Contribute's
// best-effort API.
func errsInvalidContribution(err error) *errs.Error {
	return errs.Wrap(err, errs.InvalidInput, "contribution_arguments_invalid", "贡献点参数无法编码")
}

var _ host.Contributor = (*pluginHost)(nil)

func (h *pluginHost) Contribute(ctx context.Context, point string, args any) []host.ContributionResult {
	return h.registry.Contribute(ctx, point, args)
}
