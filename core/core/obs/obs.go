// Package obs 记录操作首尾和调用树，为各入口提供同一份执行事实。
package obs

import (
	"context"
	"database/sql"
	"log/slog"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/logging"
)

// Meta 是随调用上下文传播的定位信息，不保存参数或凭据。
type Meta struct {
	Op        ids.OpID
	Parent    ids.OpID
	Node      string
	Module    string
	Name      string
	Entry     string
	Principal string
	Client    string
	ViaNode   string
	Session   string
	Agent     string
	Target    string
}

type contextKey struct{}
type callContext struct {
	meta   Meta
	logger *slog.Logger
}

// Context 返回当前调用定位信息；入口之外的上下文返回零值。
func Context(ctx context.Context) Meta {
	if c, ok := ctx.Value(contextKey{}).(callContext); ok {
		return c.meta
	}
	return Meta{}
}

// WithParent 设置内部调用的父操作；仅保留定位元数据，不改变认证身份。
func WithParent(ctx context.Context, parent ids.OpID) context.Context {
	meta := Context(ctx)
	meta.Op = parent
	return context.WithValue(ctx, contextKey{}, callContext{meta: meta, logger: Log(ctx)})
}

// Log 返回带操作、父操作、节点和模块字段的结构化日志器。
func Log(ctx context.Context) *slog.Logger {
	if c, ok := ctx.Value(contextKey{}).(callContext); ok {
		return c.logger
	}
	return logging.Log(ctx)
}

// Recorder 将调用索引持久化，日志正文由注入的 slog Handler 写入。
type Recorder struct {
	db     *sql.DB
	logger *slog.Logger
}

// New 创建操作记录器；db 必须已完成 Core 迁移。
func New(db *sql.DB, logger *slog.Logger) *Recorder { return &Recorder{db: db, logger: logger} }

// Begin 先保存操作开始事实，再把定位字段加入上下文；失败时调用方不得执行操作。
func (r *Recorder) Begin(ctx context.Context, m Meta) (context.Context, error) {
	_, err := r.db.ExecContext(ctx, `INSERT INTO op_log(id,parent,name,node,entry,principal,client,session,agent,target,started_at,via_node) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
		m.Op, nullable(string(m.Parent)), m.Name, m.Node, m.Entry, nullable(m.Principal), nullable(m.Client), nullable(m.Session), nullable(m.Agent), nullable(m.Target), time.Now().UTC().UnixMilli(), nullable(m.ViaNode))
	if err != nil {
		return ctx, errs.Wrap(err, errs.Unavailable, "operation_log_unavailable", "无法记录操作开始")
	}
	logger := r.logger.With("op", m.Op, "parent", m.Parent, "node", m.Node, "module", m.Module, "principal", m.Principal, "client", m.Client, "via_node", m.ViaNode)
	ctx = context.WithValue(ctx, contextKey{}, callContext{m, logger})
	ctx = logging.WithLogger(ctx, logger)
	logger.InfoContext(ctx, "op.start", "name", m.Name)
	return ctx, nil
}

// End 记录实际结果；即使请求上下文已取消，也要给持久化收尾一个有界期限。
func (r *Recorder) End(ctx context.Context, result *errs.Error) error {
	m := Context(ctx)
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	var code, reason, side any
	if result != nil {
		code = string(result.Code)
		reason = result.Reason
		side = string(result.SideEffect)
	}
	res, err := r.db.ExecContext(finish, `UPDATE op_log SET ended_at=?,code=?,reason=?,side_effect=? WHERE id=? AND ended_at IS NULL`, time.Now().UTC().UnixMilli(), code, reason, side, m.Op)
	if err != nil {
		return errs.Wrap(err, errs.Unavailable, "operation_log_unavailable", "无法记录操作结果")
	}
	count, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return errs.New(errs.Conflict, "operation_already_ended", "操作不存在或已经结束")
	}
	if result != nil {
		attrs := []any{"code", result.Code, "reason", result.Reason, "side_effect", result.SideEffect}
		if result.Cause != nil {
			attrs = append(attrs, "cause", result.Cause.Error())
		}
		Log(ctx).ErrorContext(finish, "op.end", attrs...)
	} else {
		Log(ctx).InfoContext(finish, "op.end")
	}
	return nil
}

// Entry 是 trace 使用的操作事实，不包含原始请求参数。
type Entry struct {
	ID        string `json:"id"`
	Parent    string `json:"parent,omitempty"`
	Name      string `json:"name"`
	Node      string `json:"node"`
	ViaNode   string `json:"via_node,omitempty"`
	StartedAt int64  `json:"started_at"`
	EndedAt   *int64 `json:"ended_at,omitempty"`
	Code      string `json:"code,omitempty"`
	Reason    string `json:"reason,omitempty"`
	Work      string `json:"work,omitempty"`
}

// Trace 读取根操作及递归子操作；不存在返回 not_found。
func (r *Recorder) Trace(ctx context.Context, id ids.OpID) ([]Entry, error) {
	rows, err := r.db.QueryContext(ctx, `WITH RECURSIVE tree(id) AS (SELECT id FROM op_log WHERE id=? UNION SELECT o.id FROM op_log o JOIN tree t ON o.parent=t.id) SELECT o.id,COALESCE(o.parent,''),o.name,o.node,o.started_at,o.ended_at,COALESCE(o.code,''),COALESCE(o.reason,''),COALESCE(o.work,''),COALESCE(o.via_node,'') FROM op_log o JOIN tree t ON o.id=t.id ORDER BY o.started_at,o.id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	entries := []Entry{}
	for rows.Next() {
		var e Entry
		if err := rows.Scan(&e.ID, &e.Parent, &e.Name, &e.Node, &e.StartedAt, &e.EndedAt, &e.Code, &e.Reason, &e.Work, &e.ViaNode); err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, errs.New(errs.NotFound, "operation_not_found", "找不到操作")
	}
	return entries, nil
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}
