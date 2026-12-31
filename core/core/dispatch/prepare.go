package dispatch

import (
	"context"
	"time"

	"github.com/wqfc09/unimi/core/contract/op"
)

// Prepared 保存授权前解析出的实际参数与资源归属。
type Prepared struct {
	Args      any
	Resources []string
	Workspace string
	// 远程绑定的后台操作按可信来源隔离。上下文仅附加已验证的授权信息。
	WorkScope   string
	WorkContext context.Context
	PersistPlan bool
	// 长任务内已授权的同步子步骤单独使用执行期限。
	WorkStepTimeout time.Duration
}

// Preparer 由组装层提供；Core 不依赖插件参数类型。
type Preparer func(context.Context, op.Def, any) (Prepared, error)

// BindPrepare 在启动时绑定实际资源解析器；解析在解码校验后、授权及缓存读取前完成。
func (d *Dispatcher) BindPrepare(prepare Preparer) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.preparer = prepare
}
