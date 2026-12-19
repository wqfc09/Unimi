package op

import "strings"

// Description 是公开目录项，不包含处理函数、资源提取函数或提供者内部状态。
// 发现结果不授予执行权限，每次调用仍须通过授权、资源检查和 Gate。
type Description struct {
	Name                  string         `json:"name"`
	ExternalName          string         `json:"external_name,omitempty"`
	Summary               string         `json:"summary"`
	Risk                  Risk           `json:"risk"`
	Mode                  Mode           `json:"mode"`
	Idempotency           Idempotency    `json:"idempotency"`
	Visibility            Visibility     `json:"visibility"`
	InputSchema           map[string]any `json:"input_schema"`
	InvocationCheckNeeded bool           `json:"invocation_check_needed"`
	ResourceCheckNeeded   bool           `json:"resource_check_needed"`
}

// ExternalToolName converts an internal dotted operation id to a provider-safe
// function name. Direct function-call APIs commonly allow letters, digits,
// hyphen and underscore but reject dots; the internal id remains unchanged.
func ExternalToolName(name string) string {
	return strings.ReplaceAll(name, ".", "_")
}
