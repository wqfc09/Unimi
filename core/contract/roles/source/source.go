// Package source 定义 source.access@1 角色；此包不包含实现。
package source

import (
	"context"
	"io"
	"io/fs"
	"time"
)

// Role 是 Manifest 中的角色名称。
const Role = "source.access"

// Version 是角色主版本。
const Version = "1"

// Source 统一 Workspace 源头的文件读写与观察。
type Source interface {
	// Kind 返回源头类型。
	Kind() string // "local" | "unimi_node" | "ssh" | "smb"
	// Stat 读取元数据；不存在返回 not_found。
	Stat(ctx context.Context, path string) (Info, error)
	// List 列举目录；路径错误返回 invalid_input，不存在返回 not_found。
	List(ctx context.Context, path string, opt ListOpt) ([]Info, error)
	// Open 打开文件并返回相同版本的元数据；不存在返回 not_found。
	Open(ctx context.Context, path string) (io.ReadCloser, Info, error)
	// Write 写入文件；ifRev 不符返回 conflict。
	Write(ctx context.Context, path string, r io.Reader, ifRev string) (Info, error) // ifRev 不符 → conflict
	// Watch 观察路径变化；不支持返回 unavailable。
	Watch(ctx context.Context, path string) (<-chan Change, error) // 可选：不支持返回 unavailable
}

// Info 描述源文件的版本、元数据与符号链接目标。
type Info struct {
	Path     string      `json:"path"`
	Size     int64       `json:"size"`
	Mode     fs.FileMode `json:"mode"`
	ModTime  time.Time   `json:"mod_time"`
	Revision string      `json:"revision"` // 内容哈希或 mtime+size；同一文件内容不变则不变
	IsDir    bool        `json:"is_dir"`
	Link     string      `json:"link"` // 符号链接目标；不跟随
}

// ListOpt 控制目录列举；Recursive 为假时只列直接子项。
type ListOpt struct {
	Recursive bool `json:"recursive"`
}

// Change 描述被观察路径的一次变化；Revision 供调用方重新读取。
type Change struct {
	Path     string `json:"path"`
	Kind     string `json:"kind"`
	Revision string `json:"revision"`
}
