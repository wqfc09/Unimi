package op

import (
	"maps"
	"slices"
	"strings"
)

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

// KeyedToolSchema 把后台任务请求的幂等键合入 MCP 参数视图，保留原始操作参数。
func KeyedToolSchema(schema map[string]any) map[string]any {
	out := maps.Clone(schema)
	props, _ := schema["properties"].(map[string]any)
	props = maps.Clone(props)
	if props == nil {
		props = map[string]any{}
	}
	props["idempotency_key"] = map[string]any{"type": "string", "minLength": 1, "maxLength": 128, "description": "每批唯一，重试同一批次须复用原键"}
	req, _ := schema["required"].([]string)
	out["properties"] = props
	out["required"] = append(slices.Clone(req), "idempotency_key")
	return out
}
