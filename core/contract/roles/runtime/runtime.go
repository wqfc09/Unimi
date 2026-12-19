// Package runtime 定义 agent.runtime@1 及真实能力声明。
package runtime

import (
	"context"
	"encoding/json"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
)

// Role 是 Manifest 中的角色名称。
const Role = "agent.runtime"

// Version 是角色主版本。
const Version = "1"

// Runtime 统一线程、回合、审批与观察接口。
type Runtime interface {
	// Info 返回驱动名称、版本及真实能力表。
	Info() Info // 名称、版本、能力表
	// Probe 无副作用探测，不开会话、不联网、不登录、不运行 MCP 或 Hook。
	Probe(ctx context.Context) (Status, error) // ★ 无副作用（见规则 3）

	// StartThread 启动线程；策略不受原生支持时返回 precondition。
	StartThread(ctx context.Context, spec ThreadSpec) (ThreadRef, error)
	// ResumeThread 恢复线程；失败返回 unavailable/resume_failed。
	ResumeThread(ctx context.Context, ref ThreadRef) (ThreadRef, error) // 必备；失败返回 unavailable/resume_failed
	// ReadThread 读取历史；不支持返回 unavailable。
	ReadThread(ctx context.Context, ref ThreadRef) (ThreadSnapshot, error) // 能力：Threads.Read
	// ForkThread 从线程或指定回合分叉；不支持返回 unavailable。
	ForkThread(ctx context.Context, ref ThreadRef, at *TurnRef) (ThreadRef, error) // 能力：Threads.Fork
	// RollbackThread 回滚至指定回合；不支持返回 precondition/rollback_unsupported。
	RollbackThread(ctx context.Context, ref ThreadRef, to TurnRef) error // 能力：Threads.Rollback
	// EndThread 结束线程；依赖不可达返回 unavailable。
	EndThread(ctx context.Context, ref ThreadRef) error

	// StartTurn 提交新回合；线程忙时返回 precondition。
	StartTurn(ctx context.Context, ref ThreadRef, in TurnInput) (TurnRef, error)
	// SteerTurn 运行中插话；不支持返回 unavailable，由 Core 排队。
	SteerTurn(ctx context.Context, t TurnRef, msg Message) error // 能力：Turns.Steer
	// InterruptTurn 请求中断；返回成功仅代表请求已发出，需等待 turn.terminal。
	InterruptTurn(ctx context.Context, t TurnRef) error // 停当前回合，线程保留

	// Respond 使用原始选项标识回答请求；请求失效返回 precondition。
	Respond(ctx context.Context, req RequestRef, ans Answer) error

	// Events 从游标开始观察事件；游标不可用返回 precondition。
	Events(ctx context.Context, ref ThreadRef, cursor string) (<-chan Event, error)
	// Inspect 观察进程、回合与后台工作；无法查询返回 unavailable。
	Inspect(ctx context.Context, ref ThreadRef) (Observed, error) // 对账用：进程是否活着、当前回合状态

	// ExportSession 导出会话；能力不支持返回 unavailable。
	ExportSession(ctx context.Context, ref ThreadRef, dst string) (SessionMeta, error)
	// ImportSession 导入会话；能力不支持返回 unavailable，路径绑定不满足返回 precondition。
	ImportSession(ctx context.Context, src string, meta SessionMeta, workdir string) (ThreadRef, error)
}

// ThreadSpec 描述一次线程启动需要的隔离环境与模型。
type ThreadSpec struct {
	Identity string            `json:"identity"` // agt_…
	Workdir  string            `json:"workdir"`  // 本沙箱里的 Workspace 根（本机路径）；同时以 UNIMI_WS_ROOT 注入
	Model    ModelRef          `json:"model"`    // 来自 magpie；"default" 是哨兵值，不得原样发给 SDK
	Policy   RuntimePolicy     `json:"policy"`
	MCP      []MCPServer       `json:"mcp"` // 只有 Unimi 一个入口（每线程独立）
	Skills   []string          `json:"skills"`
	Brief    string            `json:"brief"`
	Env      map[string]string `json:"env"` // 不含明文秘密；适配器须清除继承来的环境凭据
}

// RuntimePolicy 指定统一运行时实际实施的权限模式与操作系统沙箱类型。
type RuntimePolicy struct {
	Mode    string `json:"mode"`    // 必须是 Info().Caps.Approvals.NativeModes 之一，否则拒绝
	Sandbox string `json:"sandbox"` // "seatbelt" | "bwrap" | "container"；不允许 "none" 搭配完全权限
}

// TurnInput 是单个回合的消息、附件与脱敏上下文。
type TurnInput struct {
	Message     Message       `json:"message"`
	Attachments []Attachment  `json:"attachments"` // 存在工作目录外；路径不等于授权
	Context     []ContextItem `json:"context"`
}

// Answer 原样回传 SDK 的选项标识及用户填写内容。
type Answer struct {
	OptionID string            `json:"option_id"` // ★ 原样回传 SDK 给的选项 ID，不用显示文字
	Text     string            `json:"text"`
	Fields   map[string]string `json:"fields"` // 提问类请求的多字段回答
}

// Caps 逐项声明真实能力；安全能力不得模拟，未实测项保持 false。
type Caps struct {
	Threads struct {
		Read               bool `json:"read"`
		Fork               bool `json:"fork"`
		ForkFromTurn       bool `json:"fork_from_turn"`
		Rollback           bool `json:"rollback"`
		MultiplePerProcess bool `json:"multiple_per_process"`
	} `json:"threads"`
	Turns struct {
		Steer          bool `json:"steer"`
		QueueWhileBusy bool `json:"queue_while_busy"`
		BackgroundWork bool `json:"background_work"`
	} `json:"turns"`
	Approvals struct {
		NativeModes    []string `json:"native_modes"`          // 统一运行时实际实施的模式；保留既有字段名。
		Enforcement    string   `json:"enforcement,omitempty"` // sdk 或 provider；空表示尚未具备权限实现。
		Questions      bool     `json:"questions"`
		SurviveRestart bool     `json:"survive_restart"`
	} `json:"approvals"`
	Subagents struct {
		Supported bool `json:"supported"`
	} `json:"subagents"`
	Hooks struct {
		ToolResultNote bool `json:"tool_result_note"`
	} `json:"hooks"`
	Sessions struct {
		Export    bool `json:"export"`
		Import    bool `json:"import"`
		PathBound bool `json:"path_bound"`
	} `json:"sessions"`
	Usage struct {
		ReportsServedModel bool `json:"reports_served_model"`
		ReportsTokens      bool `json:"reports_tokens"`
	} `json:"usage"`
}

// Info 是驱动身份、版本与能力表，未实测能力必须保持 false。
type Info struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Caps    Caps   `json:"caps"`
}

// Status 是不启动会话的探测结果。
type Status struct {
	Ready  bool   `json:"ready"`
	Reason string `json:"reason,omitempty"`
}

// ModelRef 是路由与临时端点描述；default 必须在进入 SDK 前解析。
type ModelRef struct {
	Route   string `json:"route"`
	Model   string `json:"model,omitempty"`
	BaseURL string `json:"base_url,omitempty"`
	Proto   string `json:"proto,omitempty"`
	Token   string `json:"token,omitempty"`
}

// MCPServer 描述线程专用的 Unimi 入口，Header 可含临时令牌，不得记录。
type MCPServer struct {
	Name    string            `json:"name"`
	URL     string            `json:"url,omitempty"`
	Command []string          `json:"command,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
}

// ThreadRef 是按运行时实例隔离的线程引用，NativeID 必须带命名空间。
type ThreadRef struct {
	Instance string `json:"instance"`
	ID       string `json:"id"`
	NativeID string `json:"native_id"`
}

// TurnRef 是线程内的回合引用。
type TurnRef struct {
	Thread   ThreadRef `json:"thread"`
	ID       string    `json:"id"`
	NativeID string    `json:"native_id"`
}

// RequestRef 指向 SDK 发起的审批或提问请求。
type RequestRef struct {
	Thread ThreadRef `json:"thread"`
	ID     string    `json:"id"`
}

// Message 是发送给运行时的角色与文本内容。
type Message struct {
	Role string `json:"role"`
	Text string `json:"text"`
}

// Attachment 是文件附件的引用，路径本身不授予访问权限。
type Attachment struct {
	Path      string `json:"path"`
	MediaType string `json:"media_type,omitempty"`
	Name      string `json:"name,omitempty"`
}

// ContextItem 是交给运行时的已脱敏上下文。
type ContextItem struct {
	Kind     string `json:"kind"`
	Text     string `json:"text"`
	Resource string `json:"resource,omitempty"`
}

// ThreadSnapshot 是可读线程的历史快照。
type ThreadSnapshot struct {
	Thread ThreadRef      `json:"thread"`
	State  string         `json:"state"`
	Turns  []TurnSnapshot `json:"turns"`
}

// TurnSnapshot 是一个回合的已完成条目与状态。
type TurnSnapshot struct {
	Turn  TurnRef `json:"turn"`
	State string  `json:"state"`
	Items []Item  `json:"items"`
}

// Item 是 message、reasoning、tool_call、command、file_change 或 plan 条目。
type Item struct {
	ID   string          `json:"id"`
	Kind string          `json:"kind"`
	Text string          `json:"text,omitempty"`
	Data json.RawMessage `json:"data,omitempty"`
}

// Request 是等待用户响应的审批或提问。
type Request struct {
	Ref     RequestRef `json:"ref"`
	Kind    string     `json:"kind"`
	Prompt  string     `json:"prompt"`
	Options []Option   `json:"options"`
}

// Option 保留 SDK 的原始选项标识。
type Option struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

// Usage 是运行时能够真实报告的模型与 token 用量。
type Usage struct {
	Model        string `json:"model,omitempty"`
	InputTokens  int64  `json:"input_tokens"`
	OutputTokens int64  `json:"output_tokens"`
}

// Failure 是回合失败分类；usage_limit 可带重置时间。
type Failure struct {
	Kind    string      `json:"kind"`
	Message string      `json:"message"`
	ResetAt *time.Time  `json:"reset_at,omitempty"`
	Error   *errs.Error `json:"error,omitempty"`
}

// Event 是运行时统一事件；turn.delta 只转发，不持久化。
type Event struct {
	Type    string    `json:"type"`
	Cursor  string    `json:"cursor"`
	At      time.Time `json:"at"`
	Thread  ThreadRef `json:"thread"`
	Turn    *TurnRef  `json:"turn,omitempty"`
	State   string    `json:"state,omitempty"`
	Item    *Item     `json:"item,omitempty"`
	Delta   string    `json:"delta,omitempty"`
	Request *Request  `json:"request,omitempty"`
	Pending *bool     `json:"pending,omitempty"`
	Usage   *Usage    `json:"usage,omitempty"`
	Failure *Failure  `json:"failure,omitempty"`
}

// Observed 是进程存活、当前回合与后台工作的实际状态。
type Observed struct {
	Alive             bool     `json:"alive"`
	State             string   `json:"state"`
	Turn              *TurnRef `json:"turn,omitempty"`
	BackgroundPending bool     `json:"background_pending"`
}

// SessionMeta 描述可搬运会话的来源、格式与工作目录绑定。
type SessionMeta struct {
	Driver    string    `json:"driver"`
	Version   string    `json:"version"`
	NativeID  string    `json:"native_id"`
	Workdir   string    `json:"workdir"`
	PathBound bool      `json:"path_bound"`
	CreatedAt time.Time `json:"created_at"`
}

const (
	ThreadUpdated     = "thread.updated"     // 线程状态变化。
	TurnStarted       = "turn.started"       // SDK 确认回合开始。
	TurnItem          = "turn.item"          // 回合条目。
	TurnDelta         = "turn.delta"         // 可丢失流式片段。
	RequestOpened     = "request.opened"     // 请求打开。
	RequestResolved   = "request.resolved"   // 请求已回答。
	BackgroundUpdated = "background.updated" // 后台工作状态。
	UsageReported     = "usage"              // 真实用量。
	TurnTerminal      = "turn.terminal"      // 回合已终结。
)
