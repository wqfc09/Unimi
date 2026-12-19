// Package extproto 定义外部插件 NDJSON 上的 JSON-RPC 2.0 消息。
package extproto

import (
	"encoding/json"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/manifest"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/contract/roles/runtime"
)

// Version 是 JSON-RPC 消息版本。
const Version = "2.0"
const (
	Handshake    = "handshake"     // 协商契约并读取声明。
	Invoke       = "invoke"        // 提交操作。
	Status       = "status"        // 查询操作现状。
	Cancel       = "cancel"        // 请求取消。
	Reconcile    = "reconcile"     // 重新核对未终结的长任务。
	Shutdown     = "shutdown"      // 排空并结束插件。
	HostResult   = "host.result"   // 回传最终结果。
	HostProgress = "host.progress" // 回传进度。
	HostCall     = "host.call"     // 经宿主调用子操作。
	HostEmit     = "host.emit"     // 发射事件。
	HostLog      = "host.log"      // 写入结构化日志。
)

// Request 是 JSON-RPC 请求或通知，通知时省略 ID；ID 保留数字或字符串的原始类型。
type Request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// Response 是 JSON-RPC 应答，Result 与 Error 必须二选一。
type Response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// RPCError 是协议级错误；领域错误放在方法结果的公开错误对象中。
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

// HandshakeParams 是宿主发出的契约版本与插件配置。
type HandshakeParams struct {
	Contract    string          `json:"contract"`
	HostVersion string          `json:"host_version"`
	Config      json.RawMessage `json:"config"`
}

// HandshakeResult 包含插件声明与操作 schema，桥接可附带版本与实际能力表。
type HandshakeResult struct {
	Manifest   manifest.Manifest `json:"manifest"`
	Operations []OperationSchema `json:"operations"`
	Bridge     *BridgeInfo       `json:"bridge,omitempty"`
}

// OperationSchema 是不能传输 Go Handler 的操作定义投影。
type OperationSchema struct {
	Name        string          `json:"name"`
	Summary     string          `json:"summary"`
	Risk        op.Risk         `json:"risk"`
	Mode        op.Mode         `json:"mode"`
	Idempotency op.Idempotency  `json:"idempotency"`
	Visibility  op.Visibility   `json:"visibility"`
	Input       json.RawMessage `json:"input_schema"`
	Output      json.RawMessage `json:"output_schema,omitempty"`
}

// BridgeInfo 是 runtime-t3 握手的来源与驱动能力声明，不能用声明代替实测。
type BridgeInfo struct {
	Version  string                `json:"version"`
	T3Commit string                `json:"t3_commit"`
	Drivers  map[string]DriverInfo `json:"drivers"`
}

// DriverInfo 是单个 SDK 的版本与诚实能力表。
type DriverInfo struct {
	SDKVersion string       `json:"sdk_version"`
	Caps       runtime.Caps `json:"caps"`
}

// InvokeParams 是传给插件的操作执行输入。
type InvokeParams struct {
	Op       ids.OpID        `json:"op"`
	Parent   ids.OpID        `json:"parent,omitempty"`
	Name     string          `json:"name"`
	Args     json.RawMessage `json:"args"`
	Deadline time.Time       `json:"deadline,omitzero"`
	Work     ids.WorkID      `json:"work,omitempty"`
}

// InvokeResult 仅确认插件接受执行；完成状态经 host.result 返回。
type InvokeResult struct {
	Accepted bool `json:"accepted"`
}

// StatusParams 查询原操作，避免结果不明时重复执行。
type StatusParams struct {
	Op ids.OpID `json:"op"`
}

// StatusResult 是外部插件观察到的当前操作状态。
type StatusResult struct {
	Op    ids.OpID        `json:"op"`
	State string          `json:"state"`
	Data  json.RawMessage `json:"data,omitempty"`
	Error *errs.Public    `json:"error,omitempty"`
}

// CancelParams 请求取消指定操作，不代表操作已经终结。
type CancelParams struct {
	Op ids.OpID `json:"op"`
}

// CancelResult 仅确认取消请求已接收。
type CancelResult struct {
	Accepted bool `json:"accepted"`
}

// ReconcileParams 是宿主已持久化的未终结长任务。
type ReconcileParams struct {
	Open []host.WorkRecord `json:"open"`
}

// ReconcileResult 返回逐个任务的明确观察，由 Core 验证并持久化。
type ReconcileResult struct {
	Observations []host.Observation `json:"observations"`
}

// ShutdownParams 指定是否排空及最大等待毫秒数。
type ShutdownParams struct {
	Drain     bool  `json:"drain"`
	TimeoutMS int64 `json:"timeout_ms"`
}

// ShutdownResult 确认插件接受退出请求。
type ShutdownResult struct {
	Accepted bool `json:"accepted"`
}

// HostResultParams 回报操作最终结果；Error 只允许公开投影字段。
type HostResultParams struct {
	Op    ids.OpID        `json:"op"`
	OK    bool            `json:"ok"`
	Data  json.RawMessage `json:"data,omitempty"`
	Error *errs.Public    `json:"error,omitempty"`
}

// HostResultResult 确认宿主已经记录结果。
type HostResultResult struct {
	Accepted bool `json:"accepted"`
}

// HostProgressParams 回报阶段与可选进度；零进度可通过非空指针发送。
type HostProgressParams struct {
	Op    ids.OpID `json:"op"`
	Stage string   `json:"stage"`
	Done  *int64   `json:"done,omitempty"`
	Total *int64   `json:"total,omitempty"`
}

// HostProgressResult 确认宿主已经接收进度。
type HostProgressResult struct {
	Accepted bool `json:"accepted"`
}

// HostCallParams 发起带明确父操作的子调用。
type HostCallParams struct {
	Parent ids.OpID        `json:"parent"`
	Name   string          `json:"name"`
	Args   json.RawMessage `json:"args"`
}

// HostCallResult 与普通流水线结果一致。
type HostCallResult = op.Result

// HostEmitParams 是外部插件发射的事件。
type HostEmitParams = event.Event

// HostEmitResult 确认宿主已经持久化事件。
type HostEmitResult struct {
	Accepted bool `json:"accepted"`
}

// HostLogParams 是结构化日志，不得包含秘密值或临时令牌。
type HostLogParams struct {
	Op      ids.OpID       `json:"op,omitempty"`
	Level   string         `json:"level"`
	Message string         `json:"msg"`
	Fields  map[string]any `json:"fields,omitempty"`
}

// HostLogResult 确认宿主已经接收日志。
type HostLogResult struct {
	Accepted bool `json:"accepted"`
}
