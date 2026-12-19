package dispatch

import (
	"context"

	"github.com/wqfc09/unimi/core/contract/op"
)

// Prepared 保存授权前解析出的实际参数与资源归属。
type Prepared struct {
	Args      any
	Resources []string
	Workspace string
}

// Preparer 由组装层提供；Core 不依赖插件参数类型。
type Preparer func(context.Context, op.Def, any) (Prepared, error)

// BindPrepare 在启动时绑定实际资源解析器；解析在解码校验后、授权及缓存读取前完成。
func (d *Dispatcher) BindPrepare(prepare Preparer) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.preparer = prepare
}
