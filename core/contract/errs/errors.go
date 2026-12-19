// Package errs 定义冻结的十种错误码及不泄露内部原因的 JSON 投影。
package errs

import (
	"encoding/json"
	"fmt"

	"github.com/wqfc09/unimi/core/contract/base"
)

// Code 是错误大类。
type Code string

const (
	InvalidInput     Code = "invalid_input"     // 参数不合法。
	NotFound         Code = "not_found"         // 对象不存在。
	PermissionDenied Code = "permission_denied" // 权限不足。
	Conflict         Code = "conflict"          // 版本冲突。
	Precondition     Code = "precondition"      // 前提未满足。
	Unavailable      Code = "unavailable"       // 依赖不可用。
	Timeout          Code = "timeout"           // 确定未执行的超时。
	UnknownOutcome   Code = "unknown_outcome"   // 无法确认执行结果，不可直接重发。
	Cancelled        Code = "cancelled"         // 操作已取消。
	Internal         Code = "internal"          // 内部错误。
)

// SideEffect 表示副作用是否已经发生。
type SideEffect string

const (
	SideEffectNone     SideEffect = "none"     // 确定无副作用。
	SideEffectPossible SideEffect = "possible" // 可能发生。
	SideEffectDone     SideEffect = "done"     // 已发生部分或全部副作用。
)

// Error 是内部错误；Cause 和 Stage 永不进入公开 JSON。
type Error struct {
	Code        Code              `json:"code"`
	Message     string            `json:"message"`
	Reason      string            `json:"reason"`
	Op          base.OpID         `json:"op"`
	Stage       string            `json:"-"`
	Target      string            `json:"target"`
	Retryable   bool              `json:"retryable"`
	SideEffect  SideEffect        `json:"side_effect"`
	Details     map[string]any    `json:"details"`
	NextActions []base.Suggestion `json:"next_actions"`
	Cause       error             `json:"-"`
}

// New 按错误码设置默认重试与无副作用状态。
func New(code Code, reason, msg string) *Error {
	return &Error{Code: code, Reason: reason, Message: msg, Retryable: code == Unavailable || code == Timeout, SideEffect: SideEffectNone}
}

// Wrap 保留仅供日志使用的底层原因。
func Wrap(cause error, code Code, reason, msg string) *Error {
	e := New(code, reason, msg)
	e.Cause = cause
	return e
}

// Error 返回安全的人类可读消息。
func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// Unwrap 让 errors.Is 与 errors.As 可以检查内部原因。
func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// With 添加经过调用方脱敏的公开领域细节。
func (e *Error) With(k string, v any) *Error {
	if e.Details == nil {
		e.Details = map[string]any{}
	}
	e.Details[k] = v
	return e
}

// Normalize 保留契约错误；其他错误转为 internal 并把原错误放入 Cause；nil 返回 nil。
func Normalize(err error) *Error {
	if err == nil {
		return nil
	}
	if e, ok := err.(*Error); ok && e != nil {
		return e
	}
	return Wrap(err, Internal, "internal_error", "内部错误")
}

// Public 是冻结的公开错误对象，不包含堆栈、阶段或底层原因。
type Public struct {
	Code        Code              `json:"code"`
	Reason      string            `json:"reason"`
	Message     string            `json:"message"`
	Op          base.OpID         `json:"op"`
	Target      string            `json:"target"`
	Retryable   bool              `json:"retryable"`
	SideEffect  SideEffect        `json:"side_effect"`
	Details     map[string]any    `json:"details"`
	NextActions []base.Suggestion `json:"next_actions"`
}

// Projection 是 MCP 与 HTTP 共用的错误外层。
type Projection struct {
	Error Public `json:"error"`
}

// Public 返回可公开的字段；Details 和 NextActions 的内容由产生方保证不含秘密。
func (e *Error) Public() Public {
	details := e.Details
	if details == nil {
		details = map[string]any{}
	}
	next := e.NextActions
	if next == nil {
		next = []base.Suggestion{}
	}
	return Public{e.Code, e.Reason, e.Message, e.Op, e.Target, e.Retryable, e.SideEffect, details, next}
}

// Project 将内部错误包装为冻结的外部形状。
func (e *Error) Project() Projection { return Projection{e.Public()} }

// MarshalJSON 即使直接编码内部错误也只输出安全字段；外层 error 由 Project 提供。
func (e *Error) MarshalJSON() ([]byte, error) {
	if e == nil {
		return []byte("null"), nil
	}
	return json.Marshal(e.Public())
}

// HTTPStatus 返回冻结的 HTTP 状态码；未知错误码按 internal 处理。
func (c Code) HTTPStatus() int {
	switch c {
	case InvalidInput:
		return 400
	case NotFound:
		return 404
	case PermissionDenied:
		return 403
	case Conflict:
		return 409
	case Precondition:
		return 412
	case Unavailable:
		return 503
	case Timeout:
		return 504
	case UnknownOutcome:
		return 502
	case Cancelled:
		return 499
	default:
		return 500
	}
}
