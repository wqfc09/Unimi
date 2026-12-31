// Package authz 实现阶段 B 的本机身份与只读权限边界。
package authz

import (
	"context"
	"database/sql"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
)

// Principal 由可信入口建立；ID 表示人，Client 表示本次使用的客户端。
// 同一 ID 可跨节点使用，Access 只代表目标节点授予本次请求的权限。
type Principal struct {
	ID     string
	Client string
	Access Access
	// ViaNode 仅由已验证节点入口填写；空值表示本机入口。
	ViaNode string
	// TokenHash 只由令牌认证入口绑定；它是数据库定位，不是持有者凭据。
	TokenHash string
	// AgentThread 仅由绑定到已核验 Run 的内部凭据读取；它不授予额外权限。
	AgentThread string
	// SystemPlugin 仅由 Core 事件投递器设置；Dispatcher 会将其限制到该插件的 internal 操作。
	SystemPlugin string
}

// Access 与身份分开；请求 JSON 不能自行授予这些权限。
type Access struct {
	Owner    bool
	ReadOnly bool
}

// Request 是授权输入；资源由操作定义从已校验参数中提取。
type Request struct {
	Node      string
	Operation string
	Risk      op.Risk
	Resources []string
	// Discovery 只由目录发现的内部调用设置，真实业务调用保持false。
	Discovery bool
}

// Authorizer 在业务执行前按身份、操作与资源判断权限。
type Authorizer interface {
	Check(context.Context, Request) error
}

// LocalPolicy 只允许主人使用本机入口。令牌请求还需由 ScopedPolicy 核对授权范围。
type LocalPolicy struct{}

type principalKey struct{}

// WithPrincipal 绑定经过入口验证的身份。
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

// Identity 取得已验证身份，未绑定时为零值。
func Identity(ctx context.Context) Principal { p, _ := ctx.Value(principalKey{}).(Principal); return p }

// Check 根据本次请求在目标节点上的权限作出决定。
func (LocalPolicy) Check(ctx context.Context, request Request) error {
	p := Identity(ctx)
	if p.ID == "" {
		return errs.New(errs.PermissionDenied, "principal_required", "需要已验证身份")
	}
	if !p.Access.Owner && p.TokenHash == "" {
		return errs.New(errs.PermissionDenied, "local_owner_required", "本机入口需要主机所有者身份或明确授权")
	}
	if request.Risk == op.RiskRead {
		return nil
	}
	if p.Access.ReadOnly || !p.Access.Owner {
		return errs.New(errs.PermissionDenied, "read_only_profile", "当前身份只有读取权限")
	}
	switch request.Risk {
	case op.RiskWrite, op.RiskExec, op.RiskAdmin:
		return nil
	case op.RiskExternal, op.RiskDestructive:
		return errs.New(errs.Precondition, "approval_required", "该操作需要明确审批")
	default:
		return errs.New(errs.InvalidInput, "invalid_risk", "未知操作风险等级")
	}
}

// Audit 持久化授权事实；敏感操作必须在此函数成功后才能执行。
func Audit(ctx context.Context, db *sql.DB, id ids.OpID, name string, risk op.Risk, decision string, code errs.Code) error {
	p := Identity(ctx)
	_, err := db.ExecContext(ctx, `INSERT INTO audit(id,at,op,principal,action,risk,decision,code,via_node) VALUES(?,?,?,?,?,?,?,?,?)`, "aud_"+string(ids.NewOp())[3:], time.Now().UTC().UnixMilli(), id, p.ID, name, string(risk), decision, nullable(string(code)), nullable(p.ViaNode))
	if err != nil {
		return errs.Wrap(err, errs.Unavailable, "audit_unavailable", "无法保存审计记录，操作未启动")
	}
	return nil
}
func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}
