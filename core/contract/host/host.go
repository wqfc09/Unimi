// Package host 定义插件可使用的宿主能力，不暴露 Core 实现。
package host

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/wqfc09/unimi/core/contract/base"
	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/manifest"
	"github.com/wqfc09/unimi/core/contract/op"
)

// Module 是插件生命周期；生命周期失败可返回 precondition、unavailable 或 internal。
type Module interface {
	// Manifest 返回静态加载声明。
	Manifest() manifest.Manifest
	// Provision 登记操作、角色、Gate 并执行自身迁移。
	Provision(ctx context.Context, h Host) error
	// Capabilities 返回当前能力就绪状态。
	Capabilities() []Capability
	// Close 释放本插件资源，必须在三十秒内返回；超时返回 timeout。
	Close(ctx context.Context) error
}

// Reconciler 在启动与插件替换后观察给定任务，不直接修改 Core 状态。
// Core按插件和任务原主体分批，提供只读主体上下文；插件不得对账批次外的任务。
type Reconciler interface {
	// Reconcile 返回逐个任务的实际观察；部分失败时仍返回已核实项，缺失项保持 unknown。
	Reconcile(ctx context.Context, open []WorkRecord) ([]Observation, error)
}

// Observation 是提供者针对一个已分配 Work 的恢复观察；终态须有可复查证据。
type Observation struct {
	Work     ids.WorkID  `json:"work"`
	State    string      `json:"state"`
	Data     any         `json:"data,omitempty"`
	Err      *errs.Error `json:"error,omitempty"`
	Evidence *Evidence   `json:"evidence,omitempty"`
}

// Evidence 指向提供者实际检查过的整体任务结果；Reference 不得包含秘密。
// Core 校验引用、时间、类型和任务归属，提供者负责外部事实的真实性。
type Evidence struct {
	Kind       string    `json:"kind"`
	Reference  string    `json:"reference"`
	ObservedAt time.Time `json:"observed_at"`
}

const (
	ObservationSucceeded = "succeeded"     // 观察到整体任务成功。
	ObservationFailed    = "failed"        // 观察到整体任务失败。
	ObservationCancelled = "cancelled"     // 已确认整体任务停止。
	ObservationUnknown   = "unknown"       // 尚无充分证据，继续等待核对。
	EvidenceResultRecord = "result_record" // 可复查的外部结果记录或持久回执。
	EvidenceProcessExit  = "process_exit"  // 已核实的进程退出记录。
)

// Capability 描述能力状态，未就绪时 Reason 必填。
type Capability struct {
	Name   string         `json:"name"`
	Ready  bool           `json:"ready"`
	Reason string         `json:"reason,omitempty"`
	Fix    *op.Suggestion `json:"fix,omitempty"`
}

// CallerInfo 是可信入口绑定的调用来源；AgentThread 为空时表示普通客户端。
// 这些元信息不改变操作权限。
type CallerInfo struct {
	Principal   string
	Client      string
	AgentThread string
}

// Host 是按插件范围授予的宿主能力。
type Host interface {
	// RegisterOp 登记操作，重复名称返回 conflict，定义错误返回 invalid_input。
	RegisterOp(def op.Def) error
	// ProvideRole 登记角色实现；接口不匹配返回 invalid_input。
	ProvideRole(role string, impl any) error
	// AddGate 登记检查器；名称冲突返回 conflict。
	AddGate(g Gate) error
	// Call 经完整流水线执行子操作并继承父操作，可返回任一契约错误码。
	Call(ctx context.Context, req op.Request) op.Result
	// Principal 只读本次调用的已验证用户；无身份返回 permission_denied。
	Principal(ctx context.Context) (string, error)
	// Caller 只读已验证调用来源；跨节点暂不传递 Agent 身份。
	Caller(ctx context.Context) (CallerInfo, error)
	// Role 取得单一生效角色；缺失或提供者含糊返回 precondition。
	// secret.backend 禁止通过此通道取得，返回 permission_denied；读取使用 Secrets。
	Role(name string) (any, error)
	// Roles 返回多实例角色；角色不存在返回 not_found。
	// secret.backend 同样返回 permission_denied。
	Roles(name string) ([]RoleRef, error)
	// Store 返回只能访问本插件表前缀的存储能力。
	Store() Store
	// Resources 返回只读资源登记能力。
	Resources() ResourceReader
	// Events 返回 outbox 事件发射器。
	Events() Emitter
	// Lease 取得资源租约；资源被占用返回 conflict，依赖不可用返回 unavailable。
	Lease(ctx context.Context, resource string, ttl time.Duration) (Lease, error)
	// Secrets 返回只能读取 Manifest 声明引用的秘密能力。
	Secrets() SecretReader
	// Config 按配置 schema 解码；不合法配置返回 invalid_input。
	Config(target any) error
}

// ContributionResult is one plugin contribution attempted at a Core-owned
// lifecycle moment. A failed or timed-out contribution is reported to the
// caller so the surrounding operation can continue without it.
type ContributionResult struct {
	Plugin    string
	Operation string
	Data      any
	Err       *errs.Error
}

// Contributor is implemented by the Core-backed Host. It is intentionally a
// separate optional interface so existing plugin test hosts and older
// integrations remain source-compatible while contribution points roll out.
type Contributor interface {
	Contribute(context.Context, string, any) []ContributionResult
}

// Gate 在授权之后、处理函数之前检查操作前提。
type Gate interface {
	// Name 返回稳定检查器名称。
	Name() string
	// Check 拒绝时返回 precondition 或 permission_denied。
	Check(ctx context.Context, def op.Def, req op.Request) error
}

// WorkHandle 是长任务持久化与取消接口。
type WorkHandle = base.WorkHandle

// AttemptID 是外部副作用尝试标识。
type AttemptID = base.AttemptID

// Progress 是长任务进度。
type Progress = base.Progress

// Lease 代表资源占用，调用者必须观察 Lost。
type Lease interface {
	// ID 返回租约标识。
	ID() string
	// Renew 续期；丢失返回 conflict，依赖故障返回 unavailable。
	Renew(ctx context.Context) error
	// Release 幂等释放租约，存储故障返回 unavailable 或 internal。
	Release(ctx context.Context) error
	// Lost 在租约续期失败或被强制回收时关闭。
	Lost() <-chan struct{}
}

// Store 提供限定插件表前缀的 SQL 与事务能力。
type Store interface {
	// DB 返回 SQL 连接；前缀约束由宿主与依赖测试执行。
	DB() *sql.DB
	// Tx 原子执行回调及 outbox 写入；失败原样返回契约错误或归为 internal。
	Tx(ctx context.Context, fn func(Tx) error) error
}

// Tx 提供当前事务中的 SQL 与 outbox 能力，不允许插件自行提交。
type Tx interface {
	// ExecContext 执行限定表前缀的写入，SQL 失败由调用方归一化为契约错误。
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	// QueryContext 执行限定表前缀的查询。
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	// QueryRowContext 查询单行，扫描失败由调用方归一化。
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	// Emit 在当前事务内写入 outbox，失败返回 unavailable 或 internal。
	Emit(ctx context.Context, e event.Event) error
}

// Emitter 将事件持久化至 outbox。
type Emitter interface {
	// Emit 在事务外自动开启事务；无效事件返回 invalid_input，存储失败返回 unavailable 或 internal。
	Emit(ctx context.Context, e event.Event) error
}

// RoleRef 绑定提供者身份与角色实现，长任务不得静默切换提供者。
type RoleRef struct {
	Provider string
	Impl     any
}

// ResourceReader 只读访问资源登记，不提供修改授权。
type ResourceReader interface {
	// Get 读取登记记录；不存在返回 not_found，无权限返回 permission_denied。
	Get(ctx context.Context, ref ResourceRef) (Resource, error)
}

// ResourceRef 定位登记资源；快照必须同时提供 Workspace 与 ID。
// Candidate 的 Workspace 可省略；提供时必须与登记归属一致。
type ResourceRef struct {
	Kind      string `json:"kind"`
	ID        string `json:"id"`
	Workspace string `json:"workspace,omitempty"`
}

// Resource 是登记资源的只读投影；Data 按 Kind 解释。
type Resource struct {
	ID      string          `json:"id"`
	Kind    string          `json:"kind"`
	Node    string          `json:"node"`
	Version int64           `json:"version"`
	Data    json.RawMessage `json:"data"`
}

// SecretReader 只读已声明的引用，秘密值不得被持久化或记录。
type SecretReader interface {
	// Get 读取引用；未声明返回 permission_denied，不存在返回 not_found。
	Get(ctx context.Context, ref string) ([]byte, error)
}

// WorkRecord 是对账所需的长任务与副作用尝试快照。
type WorkRecord struct {
	ID            ids.WorkID      `json:"id"`
	Op            ids.OpID        `json:"op"`
	Name          string          `json:"name"`
	Plugin        string          `json:"plugin"`
	ProviderRef   string          `json:"provider_ref,omitempty"`
	ConfigVersion int64           `json:"config_version"`
	Principal     string          `json:"principal,omitempty"`
	Workspace     string          `json:"workspace,omitempty"`
	State         string          `json:"state"`
	Stage         string          `json:"stage,omitempty"`
	Progress      *Progress       `json:"progress,omitempty"`
	Result        json.RawMessage `json:"result,omitempty"`
	Attempts      []AttemptRecord `json:"attempts,omitempty"`
	Version       int64           `json:"version"`
	CreatedAt     time.Time       `json:"created_at"`
	UpdatedAt     time.Time       `json:"updated_at"`
	EndedAt       *time.Time      `json:"ended_at,omitempty"`
}

// AttemptRecord 是已登记外部副作用意图及实际结果。
type AttemptRecord struct {
	ID        AttemptID       `json:"id"`
	Work      ids.WorkID      `json:"work"`
	Ordinal   int             `json:"ordinal"`
	Kind      string          `json:"kind"`
	Intent    json.RawMessage `json:"intent"`
	State     string          `json:"state"`
	Result    json.RawMessage `json:"result,omitempty"`
	StartedAt *time.Time      `json:"started_at,omitempty"`
	EndedAt   *time.Time      `json:"ended_at,omitempty"`
}
