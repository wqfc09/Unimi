// Package op 定义操作注册、请求、结果与后续建议。
package op

import (
	"context"
	"encoding/json"
	"time"

	"github.com/wqfc09/unimi/core/contract/base"
	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/ids"
)

// Risk 决定操作默认授权策略。
type Risk string

const (
	RiskRead        Risk = "read"        // 只读。
	RiskWrite       Risk = "write"       // 修改状态或候选。
	RiskExec        Risk = "exec"        // 执行代码。
	RiskExternal    Risk = "external"    // 对外产生后果。
	RiskDestructive Risk = "destructive" // 删除、覆盖或清理。
	RiskAdmin       Risk = "admin"       // 修改权限与配置。
)

// Mode 决定同步返回或后台长任务。
type Mode string

const (
	ModeSync Mode = "sync" // 同步预算不超过十秒。
	ModeWork Mode = "work" // 立即返回长任务标识。
)

// Idempotency 声明重试的约束。
type Idempotency string

const (
	IdemNatural Idempotency = "natural" // 天然幂等。
	IdemKeyed   Idempotency = "keyed"   // 调用方提供幂等键。
	IdemNone    Idempotency = "none"    // 重试前必须查询原操作。
)

// Visibility 决定工具发现范围。
type Visibility string

const (
	VisAlways   Visibility = "always"     // 常驻入口。
	VisSearch   Visibility = "searchable" // 经搜索发现。
	VisInternal Visibility = "internal"   // 只供子操作调用。
)

// Def 是操作登记定义；Resource 必须只从参数提取资源标识。
type Def struct {
	Name        string
	Summary     string
	Risk        Risk
	Mode        Mode
	Idempotency Idempotency
	Visibility  Visibility
	Input       any
	Output      any
	Resource    func(args any) []string
	Handler     Handler
	// Timeout 是同步调用预算；零值为十秒，长轮询最多六十秒。
	Timeout time.Duration
}

// Handler 执行操作；同步模式的 w 为 nil；可返回任一契约错误码。
type Handler func(ctx context.Context, args any, w base.WorkHandle) (any, error)

// Request 是流水线输入；keyed 操作必须提供 IdempotencyKey。
type Request struct {
	Name           string          `json:"name"`
	Args           json.RawMessage `json:"args"`
	IdempotencyKey string          `json:"idempotency_key,omitempty"`
	IfVersion      *int64          `json:"if_version,omitempty"`
	Deadline       time.Time       `json:"deadline,omitzero"`
}

// Result 是统一结果；Err 与 Data 由操作结果决定，Hints 最多两条。
type Result struct {
	Op          ids.OpID      `json:"op"`
	Data        any           `json:"data,omitempty"`
	Err         *errs.Error   `json:"error,omitempty"`
	NextActions []Suggestion  `json:"next_actions,omitempty"`
	Hints       []Hint        `json:"hints,omitempty"`
	Inbox       *InboxSummary `json:"inbox,omitempty"`
}

// Suggestion 提议下一步操作，与错误投影使用同一种类型。
type Suggestion = base.Suggestion

// Hint 是当前操作命中的 Skill 提示。
type Hint struct {
	Skill   string `json:"skill"`
	Message string `json:"message"`
}

// InboxSummary 提醒未读数量与最紧急消息。
type InboxSummary struct {
	Unread int        `json:"unread"`
	Urgent *InboxItem `json:"urgent,omitempty"`
}

// InboxItem 是消息引用与简短摘要，不含完整消息正文。
type InboxItem struct {
	ID      string `json:"id"`
	Summary string `json:"summary"`
}

// WorkResult 是后台模式立即返回的结果。
type WorkResult struct {
	Work ids.WorkID `json:"work"`
}
