// Package collab 提供本机计划、追加记录与用户决策收件箱。
package collab

import (
	"context"
	"embed"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/manifest"
	"github.com/wqfc09/unimi/core/contract/op"
)

//go:embed migrations/*.sql
var migrations embed.FS

const schemaVersion = 2

// Module 保存本插件的协作记录，通过宿主核验身份与资源事实。
type Module struct {
	store     host.Store
	principal func(context.Context) (string, error)
	caller    func(context.Context) (host.CallerInfo, error)
	call      func(context.Context, op.Request) op.Result
	resources host.ResourceReader
	sessions  SessionResolver
}

// SessionBinding 是可信生命周期组件在校验当前用户归属后返回的关系。
type SessionBinding struct {
	Workspace string
	Active    bool
}

// SessionResolver 必须使用上下文里的已验证用户校验 Session 归属。
type SessionResolver func(context.Context, string) (SessionBinding, error)

// NewWithSessionResolver 仅供进程内装配；公开参数不能建立 Session 信任。
func NewWithSessionResolver(sessions SessionResolver) *Module { return &Module{sessions: sessions} }

func (*Module) Manifest() manifest.Manifest {
	return manifest.Manifest{
		ID:         "collab",
		Version:    "0.1.0",
		Contract:   manifest.ContractMajor,
		Kind:       manifest.Builtin,
		Category:   manifest.CategoryCollaboration,
		Tier:       manifest.TierL3,
		Operations: []string{"inbox.list", "inbox.send", "inbox.ack", "plan.get", "plan.update", "note.add", "note.list"},
	}
}

// Provision 原子迁移本插件表，再登记协作与收件箱操作。
func (m *Module) Provision(ctx context.Context, h host.Host) error {
	if err := ctx.Err(); err != nil {
		return errs.Wrap(err, errs.Cancelled, "cancelled", "收件箱插件初始化已取消")
	}
	m.principal = h.Principal
	m.caller = h.Caller
	m.call = h.Call
	m.resources = h.Resources()
	store := h.Store()
	if err := migrate(ctx, store); err != nil {
		return err
	}
	m.store = store
	for _, def := range m.Definitions() {
		if err := h.RegisterOp(def); err != nil {
			return err
		}
	}
	return nil
}

// Definitions 返回协作与收件箱的同步操作定义。
func (m *Module) Definitions() []op.Def {
	return []op.Def{
		{Name: "inbox.list", Summary: "列出当前调用者的待处理收件箱消息", Risk: op.RiskRead, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisAlways, Input: ListInput{}, Output: ListOutput{}, Handler: m.list},
		{Name: "inbox.send", Summary: "向当前用户创建决策请求", Risk: op.RiskWrite, Mode: op.ModeSync, Idempotency: op.IdemKeyed, Visibility: op.VisAlways, Input: SendInput{}, Output: SendOutput{}, Handler: m.send},
		{Name: "inbox.ack", Summary: "标记当前调用者的收件箱消息已处理", Risk: op.RiskWrite, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisAlways, Input: AckInput{}, Output: AckOutput{}, Handler: m.ack},
		{Name: "plan.get", Summary: "读取已验证 Session 的本机计划", Risk: op.RiskRead, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisAlways, Input: PlanGetInput{}, Output: PlanOutput{}, Handler: m.planGet},
		{Name: "plan.update", Summary: "按版本更新计划并核实完成证据", Risk: op.RiskWrite, Mode: op.ModeSync, Idempotency: op.IdemKeyed, Visibility: op.VisAlways, Input: PlanUpdateInput{}, Output: PlanOutput{}, Handler: m.planUpdate},
		{Name: "note.add", Summary: "追加当前用户可访问范围的记录", Risk: op.RiskWrite, Mode: op.ModeSync, Idempotency: op.IdemKeyed, Visibility: op.VisAlways, Input: NoteAddInput{}, Output: NoteOutput{}, Handler: m.noteAdd},
		{Name: "note.list", Summary: "列出当前用户可访问范围的记录", Risk: op.RiskRead, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Input: NoteListInput{}, Output: NoteListOutput{}, Handler: m.noteList},
	}
}

func (m *Module) Capabilities() []host.Capability {
	if m.store == nil {
		return []host.Capability{{Name: "inbox.decision_requests", Ready: false, Reason: "not_provisioned"}, {Name: "collab.notes", Ready: false, Reason: "not_provisioned"}, {Name: "collab.session_plan", Ready: false, Reason: "not_provisioned"}}
	}
	plan := host.Capability{Name: "collab.session_plan", Ready: m.sessions != nil}
	if !plan.Ready {
		plan.Reason = "session_relation_unavailable"
	}
	return []host.Capability{{Name: "inbox.decision_requests", Ready: true}, {Name: "collab.notes", Ready: true}, plan}
}

func (*Module) Close(context.Context) error { return nil }

func migrate(ctx context.Context, store host.Store) error {
	return store.Tx(ctx, func(tx host.Tx) error {
		if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS p_inbox_schema_version (
			version INTEGER PRIMARY KEY CHECK (version > 0)
		) STRICT`); err != nil {
			return migrationError(err)
		}
		var version int
		if err := tx.QueryRowContext(ctx, `SELECT coalesce(max(version), 0) FROM p_inbox_schema_version`).Scan(&version); err != nil {
			return migrationError(err)
		}
		if version > schemaVersion {
			return errs.New(errs.Precondition, "inbox_schema_too_new", "收件箱数据库版本高于当前插件")
		}
		if version == schemaVersion {
			return nil
		}

		for _, migration := range []struct {
			version int
			path    string
		}{{1, "migrations/0001_inbox.sql"}, {2, "migrations/0002_plan_note.sql"}} {
			if version >= migration.version {
				continue
			}
			schema, err := migrations.ReadFile(migration.path)
			if err != nil {
				return migrationError(err)
			}
			if _, err := tx.ExecContext(ctx, string(schema)); err != nil {
				return migrationError(err)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO p_inbox_schema_version(version) VALUES(?)`, migration.version); err != nil {
				return migrationError(err)
			}
		}
		return nil
	})
}

func migrationError(err error) error {
	return errs.Wrap(err, errs.Internal, "inbox_migration_failed", "收件箱数据库迁移失败")
}

var _ host.Module = (*Module)(nil)
