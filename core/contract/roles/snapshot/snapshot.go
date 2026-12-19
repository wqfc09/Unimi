// Package snapshot 定义 snapshot.store@1 角色；此包不包含实现。
package snapshot

import (
	"context"
	"io"
	"time"

	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/roles/source"
)

// Role 是 Manifest 中的角色名称。
const Role = "snapshot.store"

// Version 是角色主版本。
const Version = "1"

// Store 表示一个快照存放位置。
type Store interface {
	// Location 返回存放位置名称。
	Location() string // 位置名，如 "local" | "nas" | "cloud"
	// Access 返回 direct 或 restore 访问方式。
	Access() string // "direct"：由 Unimi 节点服务，可读单个文件（ReadFile 可用）
	// "restore"：只能整体 Restore（Drive、GitHub、裸 S3）
	// ReadFile 读取单个文件；restore 位置返回 unavailable，不存在返回 not_found。
	ReadFile(ctx context.Context, ws, id, path string) (io.ReadCloser, Info, error) // restore 类返回 unavailable
	// List 列举 Workspace 的快照；依赖不可达返回 unavailable。
	List(ctx context.Context, ws string) ([]SnapInfo, error)
	// Push 写入新快照；失败按副作用是否发生返回契约错误。
	Push(ctx context.Context, ws string, src string, meta SnapMeta, w host.WorkHandle) (SnapInfo, error)
	// Restore 恢复快照至目标路径；不存在返回 not_found。
	Restore(ctx context.Context, ws string, id string, dst string, w host.WorkHandle) error
	// Verify 检查快照内容；依赖不可达返回 unavailable。
	Verify(ctx context.Context, ws string, id string) (VerifyResult, error)
	// Forget 仅删除快照索引；存放位置不可达返回 unavailable。
	Forget(ctx context.Context, ws string, id string) error // 只删索引；prune 另行调度
	// CopyFrom 从另一位置补传；分块参数不兼容返回 precondition。
	CopyFrom(ctx context.Context, ws, id string, src Store, w host.WorkHandle) (SnapInfo, error) // 补传；restic copy，要求两边分块参数相同
}

// ImmutableRestorer 将指定原生编号的快照恢复到调用方的私有临时目录。
// 实现应读取确切的不可变对象，不使用逻辑编号重新查找或改写仓库。
type ImmutableRestorer interface {
	RestoreNative(ctx context.Context, ws, nativeID, dst string) error
}

// SnapMeta 是写入快照时的 Workspace 与版本元数据。
type SnapMeta struct {
	Snapshot  string            `json:"snapshot"` // "S-0042"
	Workspace string            `json:"workspace"`
	Kind      string            `json:"kind"`       // "git" | "plain" | "hybrid"
	GitCommit string            `json:"git_commit"` // 可空
	Tags      map[string]string `json:"tags"`
}

// SnapInfo 是存放位置观察到的快照索引。
type SnapInfo struct {
	Snapshot  string    `json:"snapshot"`
	NativeID  string    `json:"native_id"` // "restic:a1b2c3d4"
	Size      int64     `json:"size"`
	CreatedAt time.Time `json:"created_at"`
}

// Info 与源文件信息共用同一数据形状。
type Info = source.Info

// VerifyResult 报告快照内容是否通过校验及未通过项。
type VerifyResult struct {
	OK     bool     `json:"ok"`
	Issues []string `json:"issues,omitempty"`
}
