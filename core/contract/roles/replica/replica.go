// Package replica 定义 Agent 文件视图的物化角色；它不拥有 Workspace 权威或候选合入权限。
package replica

import (
	"context"
	"time"

	"github.com/wqfc09/unimi/core/contract/host"
)

// Role 是 Manifest 中的角色名称。
const Role = "replica.materializer"

// Version 是角色主版本。
const Version = "1"

// Materializer 是文件 Replica 的最小 Core 角色。路径、权限和候选合入仍
// 由 Core 控制；provider 只返回不含宿主路径的引用。
type Materializer interface {
	Baseline(context.Context, BaselineInput) (BaselineReceipt, error)
	Materialize(context.Context, MaterializeInput) (ReplicaReceipt, error)
	CaptureDelta(context.Context, CaptureDeltaInput) (DeltaReceipt, error)
	Release(context.Context, ReleaseInput) (ReleaseReceipt, error)
	Capabilities() []host.Capability
}

// ProbeProvider 是可选的无副作用 provider 探测接口。
type ProbeProvider interface {
	Probe(context.Context, ProbeInput) (ProbeReceipt, error)
}

// Inspector 是可选的对账接口。
type Inspector interface {
	Inspect(context.Context, InspectInput) (InspectReceipt, error)
}

// Cleaner is an optional trusted janitor hook. Release only changes the
// lifecycle state; Cleanup removes provider directories after Core confirms
// that no lease, Work, or candidate reference remains.
type Cleaner interface {
	Cleanup(context.Context, CleanupInput) error
}

// DeltaCollector is a compatibility spelling used by callers that describe
// the operation as CollectDelta. The frozen role name remains CaptureDelta.
type DeltaCollector interface {
	CollectDelta(context.Context, CaptureDeltaInput) (DeltaReceipt, error)
}

// Provider 是实现了最小角色以及探测、对账扩展的完整 provider。
type Provider interface {
	Materializer
	ProbeProvider
	Inspector
}

// ProbeInput 描述一次不产生外部副作用的 provider 能力探测。
type ProbeInput struct {
	Workspace string   `json:"workspace"`
	Source    string   `json:"source"`
	Revision  string   `json:"revision"`
	Owner     string   `json:"owner"`
	Excludes  []string `json:"excludes,omitempty"`
	Mode      string   `json:"mode,omitempty"`
}

// ProbeReceipt 是能力探测回执；Reason 在 Ready=false 时必须可供人理解。
type ProbeReceipt struct {
	Provider string `json:"provider"`
	Mode     string `json:"mode"`
	Ready    bool   `json:"ready"`
	Reason   string `json:"reason,omitempty"`
}

// BaselineInput 指定不可变基线。Source 是逻辑资源引用（例如 S-0042），
// 不允许传入宿主绝对路径。
type BaselineInput struct {
	Workspace string   `json:"workspace"`
	Source    string   `json:"source"`
	Revision  string   `json:"revision"`
	Owner     string   `json:"owner"`
	Excludes  []string `json:"excludes,omitempty"`
}

// BaselineReceipt 是不可变基线的 opaque 回执。
type BaselineReceipt struct {
	BaselineID      string    `json:"baseline_id"`
	Workspace       string    `json:"workspace"`
	Source          string    `json:"source"`
	Revision        string    `json:"revision"`
	ResourceVersion int64     `json:"resource_version"`
	ManifestRef     string    `json:"manifest_ref"`
	CapturedAt      time.Time `json:"captured_at"`
}

// MaterializeInput 请求把基线物化为一个私有 Replica。Destination 只供可信
// 装配层使用，禁止序列化到回执、Work intent 或事件。
type MaterializeInput struct {
	BaselineID  string          `json:"baseline_id"`
	ReplicaID   string          `json:"replica_id"`
	Owner       string          `json:"owner"`
	WorkRef     string          `json:"-"`
	Work        host.WorkHandle `json:"-"`
	CheckoutID  string          `json:"-"`
	Destination string          `json:"-"`
	Mode        string          `json:"mode,omitempty"`
}

// ReplicaReceipt 是物化回执；PathRef 只能是 provider 管理的 opaque 引用。
type ReplicaReceipt struct {
	ReplicaID      string    `json:"replica_id"`
	BaselineID     string    `json:"baseline_id"`
	Owner          string    `json:"owner"`
	Provider       string    `json:"provider"`
	Materializer   string    `json:"materializer"`
	PathRef        string    `json:"path_ref"`
	Handle         string    `json:"handle"`
	State          string    `json:"state"`
	LeaseID        string    `json:"lease_id,omitempty"`
	MaterializedAt time.Time `json:"materialized_at"`
}

// InspectInput 请求读取一个 Replica 的状态。
type InspectInput struct {
	ReplicaID string `json:"replica_id"`
	Owner     string `json:"owner"`
}

// InspectReceipt 是对账用的状态投影，不暴露宿主路径。
type InspectReceipt struct {
	ReplicaID   string `json:"replica_id"`
	BaselineID  string `json:"baseline_id"`
	Owner       string `json:"owner"`
	Provider    string `json:"provider"`
	PathRef     string `json:"path_ref"`
	Handle      string `json:"handle"`
	State       string `json:"state"`
	LeaseID     string `json:"lease_id,omitempty"`
	ManifestRef string `json:"manifest_ref,omitempty"`
	Dirty       bool   `json:"dirty"`
}

// CaptureDeltaInput 指定以哪一个基线比较 Replica。
type CaptureDeltaInput struct {
	ReplicaID           string          `json:"replica_id"`
	BaselineID          string          `json:"baseline_id"`
	Owner               string          `json:"owner"`
	IncludeBuildOutputs bool            `json:"include_build_outputs,omitempty"`
	WorkRef             string          `json:"-"`
	Work                host.WorkHandle `json:"-"`
}

// ManifestEntry 是 provider 清单中的中性条目；Path 始终为 Workspace 相对路径。
type ManifestEntry struct {
	Path    string    `json:"path"`
	Kind    string    `json:"kind"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"mtime"`
	Digest  string    `json:"digest,omitempty"`
	Mode    uint32    `json:"mode,omitempty"`
	Link    string    `json:"link,omitempty"`
}

// ArtifactRef 指向 provider 受控的内容引用；Ref 不得是宿主路径或秘密。
type ArtifactRef struct {
	Ref    string `json:"ref"`
	Kind   string `json:"kind"`
	Size   int64  `json:"size"`
	Digest string `json:"digest,omitempty"`
}

// Change 描述一项中性文件变更。删除项只出现在 ChangeSet.Deleted。
type Change struct {
	Path     string       `json:"path"`
	Kind     string       `json:"kind"`
	Size     int64        `json:"size"`
	ModTime  time.Time    `json:"mtime"`
	Mode     uint32       `json:"mode,omitempty"`
	Link     string       `json:"link,omitempty"`
	Digest   string       `json:"digest,omitempty"`
	BaseRef  string       `json:"base_ref,omitempty"`
	Artifact *ArtifactRef `json:"artifact,omitempty"`
	// ContentRef/ArtifactRef are aliases retained for consumers that use the
	// explicit wire names; provider implementations should populate both.
	ContentRef  string       `json:"content_ref,omitempty"`
	ArtifactRef *ArtifactRef `json:"artifact_ref,omitempty"`
}

// ChangeSet 是与 provider 无关的改动表示。
type ChangeSet struct {
	BaselineRef string   `json:"baseline_ref"`
	Changed     []Change `json:"changed,omitempty"`
	Deleted     []string `json:"deleted,omitempty"`
	Exclusions  []string `json:"exclusions,omitempty"`
}

// DeltaReceipt 返回改动集及其受控引用。
type DeltaReceipt struct {
	ReplicaID   string       `json:"replica_id"`
	BaselineID  string       `json:"baseline_id"`
	Provider    string       `json:"provider"`
	Changed     []Change     `json:"changed,omitempty"`
	Deleted     []string     `json:"deleted,omitempty"`
	ManifestRef string       `json:"manifest_ref"`
	ArtifactRef *ArtifactRef `json:"artifact_ref,omitempty"`
	SizeBytes   int64        `json:"size_bytes"`
	Exclusions  []string     `json:"exclusions,omitempty"`
	CapturedAt  time.Time    `json:"captured_at"`
}

// ReleaseInput 释放 Replica。存在未捕获改动时 provider 不得静默 discard。
type ReleaseInput struct {
	ReplicaID        string          `json:"replica_id"`
	Owner            string          `json:"owner"`
	Disposition      string          `json:"disposition"`
	ExpectedBaseline string          `json:"expected_baseline"`
	WorkRef          string          `json:"-"`
	Work             host.WorkHandle `json:"-"`
}

// ReleaseReceipt 是释放后的状态投影。
type ReleaseReceipt struct {
	ReplicaID  string    `json:"replica_id"`
	State      string    `json:"state"`
	DeltaRef   string    `json:"delta_ref,omitempty"`
	ReleasedAt time.Time `json:"released_at"`
}

type CleanupInput struct {
	ReplicaID string `json:"replica_id"`
	Owner     string `json:"owner"`
}
