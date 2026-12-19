// Package base 提供公共契约中用于打破循环依赖的最小叶子类型。
package base

// OpID 是完整操作标识。
type OpID string

// Short 返回用于展示的末六位，不可用于存储或传输。
func (id OpID) Short() string {
	s := string(id)
	if len(s) > 6 {
		return "op_" + s[len(s)-6:]
	}
	return s
}

// WorkID 是长任务标识。
type WorkID string

// EventID 是事件标识。
type EventID string

// AttemptID 是副作用尝试标识。
type AttemptID string

// Suggestion 是可供调用方执行的下一步操作。
type Suggestion struct {
	Op   string         `json:"op"`
	Args map[string]any `json:"args,omitempty"`
	Why  string         `json:"why"`
}

// Progress 是可选的已完成量和总量。
type Progress struct {
	Done  int64 `json:"done"`
	Total int64 `json:"total"`
}

// WorkHandle 由宿主提供；持久化失败返回 internal 或 unavailable。
type WorkHandle interface {
	// ID 返回当前长任务标识。
	ID() WorkID
	// Stage 报告阶段与可选进度。
	Stage(name string, progress *Progress)
	// Intent 在副作用执行前记录意图，失败时不得执行副作用。
	Intent(kind string, data any) (AttemptID, error)
	// Outcome 记录已登记尝试的实际结果，未知尝试返回 not_found。
	Outcome(a AttemptID, result any, err error) error
	// Cancelled 在请求取消时关闭；不表示任务已经终结。
	Cancelled() <-chan struct{}
}
