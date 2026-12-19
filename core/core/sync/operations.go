package sync

import (
	"context"
	"strconv"

	"github.com/wqfc09/unimi/core/contract/base"
	"github.com/wqfc09/unimi/core/contract/envelope"
	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/contract/op"
)

// PullInput is the wire-compatible input for sync.pull. The Core operation
// keeps the transport envelope in contract while exposing a local Input type
// for dispatcher decoding and generated schemas.
type PullInput struct {
	ResourceIDs []string          `json:"resource_ids" doc:"要补拉的资源标识"`
	Since       map[string]string `json:"since" doc:"各资源已接收的最后序号"`
}

// SummaryInput requires the caller to name the resources it is authorized to
// inspect. An omitted or empty list is rejected at the operation boundary.
type SummaryInput struct {
	ResourceIDs []string `json:"resource_ids" doc:"要读取摘要的资源标识"`
}

// ResyncInput is the explicit wire shape; resource-specific snapshots are a
// later adapter and therefore return a visible deferred error in this MVP.
type ResyncInput struct {
	ResourceID string `json:"resource_id" doc:"需要完整重同步的资源标识"`
}

// MaxPullEvents bounds one synchronous pull response. Callers that need more
// events continue from the last sequence in a subsequent request.
const MaxPullEvents = 100

// Definitions exposes the local facts needed by the node sync protocol. The
// handlers only read the local database; network dispatch and resync state
// materialization remain outside this package.
func (r *Replica) Definitions() []op.Def {
	return []op.Def{
		{
			Name:        envelope.SyncSummary,
			Summary:     "读取本机同步摘要",
			Risk:        op.RiskRead,
			Mode:        op.ModeSync,
			Idempotency: op.IdemNatural,
			Visibility:  op.VisInternal,
			Input:       SummaryInput{},
			Output:      envelope.Summary{},
			Resource:    func(args any) []string { return args.(SummaryInput).ResourceIDs },
			Handler: func(ctx context.Context, args any, _ base.WorkHandle) (any, error) {
				return r.Summary(ctx, args.(SummaryInput).ResourceIDs)
			},
		},
		{
			Name:        envelope.SyncPull,
			Summary:     "读取本机保留的同步事件",
			Risk:        op.RiskRead,
			Mode:        op.ModeSync,
			Idempotency: op.IdemNatural,
			Visibility:  op.VisInternal,
			Input:       PullInput{},
			Output:      []event.Event{},
			Resource:    func(args any) []string { return args.(PullInput).ResourceIDs },
			Handler: func(ctx context.Context, args any, _ base.WorkHandle) (any, error) {
				input := args.(PullInput)
				since := make(map[string]int64, len(input.Since))
				for resource, raw := range input.Since {
					seq, err := strconv.ParseInt(raw, 10, 64)
					if err != nil || seq < 0 || strconv.FormatInt(seq, 10) != raw {
						return nil, errs.New(errs.InvalidInput, "sync_pull_sequence_invalid", "同步补拉序号必须是十进制字符串").With("resource", resource)
					}
					since[resource] = seq
				}
				return r.Pull(ctx, envelope.Pull{ResourceIDs: input.ResourceIDs, Since: since}, MaxPullEvents)
			},
		},
		{
			Name:        envelope.SyncResync,
			Summary:     "完整资源重同步（等待资源适配器）",
			Risk:        op.RiskRead,
			Mode:        op.ModeSync,
			Idempotency: op.IdemNatural,
			Visibility:  op.VisInternal,
			Input:       ResyncInput{},
			Output:      envelope.Resync{},
			Resource:    func(args any) []string { return []string{args.(ResyncInput).ResourceID} },
			Handler: func(context.Context, any, base.WorkHandle) (any, error) {
				return nil, errs.New(errs.Precondition, "sync_resync_unavailable", "资源专用重同步适配器尚未接入")
			},
		},
	}
}
