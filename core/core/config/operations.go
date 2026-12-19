package config

import (
	"context"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/op"
)

// TestInput 允许验证指定候选文件；省略时读取本节点config.toml。
type TestInput struct {
	Path string `json:"path,omitempty" doc:"待验证TOML文件；省略时使用本节点config.toml"`
}

// Definitions 只暴露验证与运行期Reload，启动应用接口不向客户端开放。
func (m *Manager) Definitions(defaultPath string) []op.Def {
	return []op.Def{
		{Name: "config.test", Summary: "检查TOML候选并列出需要重启的字段", Risk: op.RiskRead, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Input: TestInput{}, Handler: func(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
			path := args.(TestInput).Path
			if path == "" {
				path = defaultPath
			}
			candidate, err := Load(path)
			if err != nil {
				return nil, err
			}
			return m.Test(candidate)
		}},
		{Name: "config.reload", Summary: "校验并应用本节点TOML，不修改运行中的Work版本", Risk: op.RiskAdmin, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Handler: func(ctx context.Context, _ any, _ host.WorkHandle) (any, error) {
			candidate, err := Load(defaultPath)
			if err != nil {
				return nil, err
			}
			return m.Reload(ctx, candidate)
		}},
	}
}
