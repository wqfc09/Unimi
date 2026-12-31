package host

import (
	"github.com/wqfc09/unimi/core/contract/manifest"
	"github.com/wqfc09/unimi/core/contract/op"
)

// AgentProvider 由业务插件声明，组装层为操作绑定执行器。
type AgentProvider struct {
	ID       string
	Category manifest.PluginCategory
	Skills   []manifest.AgentSkill
	Tools    []AgentOperation
}

// AgentOperation 将操作定义和面向 Agent 的交付信息一起登记。
type AgentOperation struct {
	Def  op.Def
	Tool manifest.AgentTool
}

// BoundInput 提供本次操作指定的环境绑定。
type BoundInput interface {
	BindingID() string
}
