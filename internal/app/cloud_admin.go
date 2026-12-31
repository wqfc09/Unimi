package app

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/dispatch"
	"github.com/wqfc09/unimi/core/core/work"
	"github.com/wqfc09/unimi/plugins/runtime-agent-env/cloud"
	unimitools "github.com/wqfc09/unimi/plugins/unimi-tools"
)

type cloudAdmin struct {
	env        *cloud.Module
	dispatcher *dispatch.Dispatcher
	manager    *work.Manager
	db         *sql.DB
}

type cloudWorkSummary struct {
	ID        ids.WorkID     `json:"id"`
	Name      string         `json:"name"`
	Stage     string         `json:"stage"`
	State     string         `json:"state"`
	Progress  *host.Progress `json:"progress,omitempty"`
	CreatedAt time.Time      `json:"created_at"`
	UpdatedAt time.Time      `json:"updated_at"`
}

func (a cloudAdmin) handle(ctx context.Context, b cloud.Binding, args any) (any, error) {
	cancel, cancelling := args.(cloud.AdminCancelInput)
	tasks, err := a.open(ctx, b, cancel.Work)
	if err != nil {
		return nil, err
	}
	if cancelling {
		if len(tasks) != 1 || string(tasks[0].ID) != cancel.Work {
			return nil, errs.New(errs.PermissionDenied, "work_binding_required", "当前绑定没有这项未结束任务")
		}
		id := tasks[0].ID
		if err := a.manager.RequestCancel(ctx, id); err != nil {
			return nil, err
		}
		var state string
		if err := a.db.QueryRowContext(ctx, "SELECT state FROM work WHERE id=?", id).Scan(&state); err != nil {
			return nil, err
		}
		return map[string]any{"id": id, "state": state}, nil
	}
	result, err := a.env.AdminDirectory(b, a.dispatcher.RegisteredDescription)
	if err != nil {
		return nil, err
	}
	result["work"] = tasks
	return result, nil
}

// OAuth 的委托客户端保留在操作日志中，OAuth 应用 ID 则取自绑定。两者都参与原任务的范围计算。
func (a cloudAdmin) open(ctx context.Context, b cloud.Binding, id string) ([]cloudWorkSummary, error) {
	rows, err := a.db.QueryContext(ctx, `SELECT w.id,w.name,coalesce(w.stage,''),w.state,w.progress_done,w.progress_total,w.created_at,w.updated_at,w.provider_ref,o.principal,o.client
        FROM work w JOIN op_log o ON o.id=w.op AND o.work=w.id AND o.principal=w.principal
        WHERE w.plugin=? AND w.ended_at IS NULL AND o.client IS NOT NULL AND w.provider_ref IS NOT NULL
        AND (?='' OR w.id=?) ORDER BY w.created_at,w.id`, unimitools.ID, id, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []cloudWorkSummary{}
	for rows.Next() {
		var task cloudWorkSummary
		var created, updated int64
		var done, total sql.NullInt64
		var ref string
		var p authz.Principal
		if err := rows.Scan(&task.ID, &task.Name, &task.Stage, &task.State, &done, &total, &created, &updated, &ref, &p.ID, &p.Client); err != nil {
			return nil, err
		}
		if !strings.HasPrefix(ref, unimitools.ID+":"+bindingRef(p, b)+":") {
			continue
		}
		task.Name, task.Stage = a.env.ExternalName(task.Name), a.env.ExternalName(task.Stage)
		if done.Valid || total.Valid {
			task.Progress = &host.Progress{Done: done.Int64, Total: total.Int64}
		}
		task.CreatedAt, task.UpdatedAt = time.UnixMilli(created).UTC(), time.UnixMilli(updated).UTC()
		out = append(out, task)
	}
	return out, rows.Err()
}
