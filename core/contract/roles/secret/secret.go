// Package secret 定义 secret.backend@1 角色；此包不包含实现。
package secret

import (
	"context"
)

// Role 是 Manifest 中的角色名称。
const Role = "secret.backend"

// Version 是角色主版本。
const Version = "1"

// Backend 提供秘密值的读写与引用列举。
type Backend interface {
	// Get 读取秘密值；引用不存在返回 not_found。
	Get(ctx context.Context, ref string) ([]byte, error) // ref 如 "secret://gdrive/token"
	// Set 设置秘密值；引用无效返回 invalid_input，无权限返回 permission_denied。
	Set(ctx context.Context, ref string, v []byte) error
	// Delete 删除秘密值；无权限返回 permission_denied。
	Delete(ctx context.Context, ref string) error
	// List 只列举引用；后端不可达返回 unavailable。
	List(ctx context.Context, prefix string) ([]string, error) // 只返回引用，不返回值
}
