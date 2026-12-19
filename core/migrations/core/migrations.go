// Package migrations 提供编译进 Core 的只向前迁移。
package migrations

import "embed"

// FS 包含 Core SQL 迁移；插件使用各自的版本表。
//
//go:embed *.sql
var FS embed.FS
