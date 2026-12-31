package app

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/work"
	"github.com/wqfc09/unimi/internal/unimissh"
	"github.com/wqfc09/unimi/plugins/runtime-agent-env/cloud"
	unimitools "github.com/wqfc09/unimi/plugins/unimi-tools"
)

type workSyncInput struct {
	Client  string `json:"client"`
	Binding string `json:"binding"`
	Work    string `json:"work"`
}

type workView struct {
	Work        string                   `json:"work"`
	Version     int64                    `json:"version"`
	State       string                   `json:"state"`
	Executor    string                   `json:"executor"`
	Step        int                      `json:"step"`
	Remote      string                   `json:"remote"`
	Observation *unimissh.JobObservation `json:"observation,omitempty"`
	SyncedAt    time.Time                `json:"synced_at"`
}

func sshMirror(s work.MirrorSnapshot) *unimissh.JobMirror {
	if s.Steps == 0 {
		return nil
	}
	m := &unimissh.JobMirror{Version: s.Version, State: s.State, PlanDigest: s.PlanDigest, Steps: s.Steps, Uncertain: s.Uncertain}
	for _, item := range s.Completed {
		m.Receipts = append(m.Receipts, item.ResultDigest)
	}
	return m
}

// 查询时在入口汇合两个独立事实。执行端退出不代表批次已经完成，只有原 worker 可提交结果。
func (r *cloudRuntime) workSync(env *cloud.Module, db *sql.DB) op.Def {
	return op.Def{Name: "local.work_sync", Summary: "同步原任务与执行节点的 SSH 进度", Risk: op.RiskRead, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Input: workSyncInput{}, Output: workView{}, Handler: func(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
		in := args.(workSyncInput)
		ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
		defer cancel()
		p := authz.Identity(ctx)
		denied := errs.New(errs.PermissionDenied, "work_binding_required", "请使用本人原任务与已启用的绑定")
		if err := db.QueryRowContext(ctx, `SELECT o.client FROM op_log o JOIN work w ON w.op=o.id AND w.id=o.work
			WHERE w.id=? AND w.plugin=? AND w.principal=? AND o.principal=w.principal AND o.client IS NOT NULL`, in.Work, unimitools.ID, p.ID).Scan(&p.Client); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, denied
			}
			return nil, err
		}
		bound, b, err := env.Resolve(context.WithValue(ctx, developmentOrigin{}, developmentCaller{mcp: in.Client}), in.Binding, "env.ssh")
		if err != nil {
			return nil, denied
		}
		ref := bindingRef(p, b)
		record, err := r.manager.Mirror(ctx, ids.WorkID(in.Work), p.ID, ref, r.version())
		if err != nil {
			return nil, err
		}
		if record.LastKind != "env.ssh" {
			return nil, errs.New(errs.Precondition, "ssh_attempt_required", "当前步骤没有可同步的 SSH 回执")
		}
		stop := context.AfterFunc(cloud.Lifetime(bound), cancel)
		defer stop()
		if !r.links.begin() {
			return nil, errs.New(errs.Unavailable, "node_channel_stopping", "节点服务正在结束")
		}
		defer r.links.workers.Done()
		client, err := r.authorizedSSH(ctx, b)
		if err != nil {
			return nil, err
		}
		observed, err := client.SyncJob(ctx, jobToken(ref, in.Work, string(record.LastAttempt)), sshMirror(record))
		view := workView{Work: in.Work, State: record.State, Version: record.Version, Step: record.LastOrdinal, Executor: b.Node, SyncedAt: time.Now().UTC()}
		if cloud.Lifetime(bound).Err() != nil {
			return nil, denied
		}
		if errors.Is(err, unimissh.ErrJobMissing) {
			view.Remote = "missing"
			return view, nil
		}
		if err != nil {
			return nil, errs.New(errs.Unavailable, "ssh_observation_failed", "无法同步执行节点进度，请稍后查询原任务")
		}
		view.Observation = &observed
		view.Remote = "running"
		if observed.ExitCode != nil {
			view.Remote = "exited"
		}
		return view, nil
	}}
}
