package restic

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"path"
	"strings"
	"time"
	"unicode"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/roles/snapshot"
)

// GDrivePresenceProvider adapts a provider-owned GDrive Snapshot index to the
// Core-neutral snapshot.PresenceProvider capability. OAuth configuration is
// supplied for one operation only; it is never retained by this adapter.
type GDrivePresenceProvider struct {
	Runner     RcloneIndexRunner
	Config     GDriveConfig
	Node       string
	FreshFor   time.Duration
	ReadConfig func(context.Context) ([]byte, error)
}

// ObservePresence reads and validates one provider-owned index. It returns a
// Presence observation only after the index identity matches the request.
func (p GDrivePresenceProvider) ObservePresence(ctx context.Context, request snapshot.PresenceRequest) ([]snapshot.PresenceObservation, error) {
	if strings.TrimSpace(p.Node) == "" || p.FreshFor < 0 || p.ReadConfig == nil {
		return nil, errs.New(errs.InvalidInput, "gdrive_presence_config_invalid", "GDrive presence provider 配置无效")
	}
	if _, err := SnapshotIndexPath(request.Workspace, request.Snapshot); err != nil {
		return nil, err
	}
	config, err := p.ReadConfig(ctx)
	if err != nil {
		return nil, errs.Wrap(err, errs.Unavailable, "gdrive_oauth_config_unavailable", "无法获取 GDrive 临时授权配置")
	}
	data, err := p.Runner.ReadIndex(ctx, p.Config, request.Workspace, request.Snapshot, config)
	if err != nil {
		return nil, err
	}
	record, err := DecodeSnapshotIndex(data)
	if err != nil {
		return nil, err
	}
	if record.Workspace != request.Workspace || record.Snapshot != request.Snapshot {
		return nil, errs.New(errs.InvalidInput, "snapshot_index_identity_mismatch", "Snapshot index 与观察请求不匹配")
	}
	object, err := indexObject(p.Config, request.Workspace, request.Snapshot)
	if err != nil {
		return nil, err
	}
	observedAt := time.Now().UTC()
	presence, err := SnapshotIndexPresence(record, p.Node, object, observedAt, p.FreshFor, true)
	if err != nil {
		return nil, err
	}
	return []snapshot.PresenceObservation{presence}, nil
}

// GDriveConfig describes the rclone-facing part of a GDrive-backed restic
// location. It is deliberately a plugin type: Core sees only Repository and
// the snapshot presence contract, never a Google or rclone configuration.
type GDriveConfig struct {
	Remote string // rclone remote name, for example "gdrive"
	Root   string // directory inside that remote
	Access string // "read" or "append-only"
}

// Validate rejects path traversal and shell-sensitive values before a remote
// reference or command line is built. Credentials are intentionally absent.
func (c GDriveConfig) Validate() error {
	if !validRemoteName(c.Remote) {
		return errs.New(errs.InvalidInput, "gdrive_remote_invalid", "GDrive rclone remote 名称无效")
	}
	if strings.Contains(c.Root, "//") {
		return errs.New(errs.InvalidInput, "gdrive_root_invalid", "GDrive 根目录不能包含重复斜杠")
	}
	root := strings.Trim(c.Root, "/")
	if root == "" || strings.ContainsAny(root, ":\\\x00\r\n") {
		return errs.New(errs.InvalidInput, "gdrive_root_invalid", "GDrive 根目录必须是非空的远端相对路径")
	}
	for _, part := range strings.Split(root, "/") {
		if !validRemoteName(part) || part == "." || part == ".." {
			return errs.New(errs.InvalidInput, "gdrive_root_invalid", "GDrive 根目录包含无效路径段")
		}
	}
	if c.Access != "read" && c.Access != "append-only" {
		return errs.New(errs.InvalidInput, "gdrive_access_invalid", "GDrive 存放位置必须声明 read 或 append-only")
	}
	return nil
}

// RepositoryRef returns the restic rclone repository form. This does not
// perform OAuth or write a config; the trusted-node Secret/Authz adapter does
// that immediately around the restic process.
func (c GDriveConfig) RepositoryRef() (string, error) {
	if err := c.Validate(); err != nil {
		return "", err
	}
	return "rclone:" + c.Remote + ":" + strings.Trim(c.Root, "/"), nil
}

// SnapshotIndexPath is a deterministic, provider-owned cache key. It is an
// observation index only; the restic repository remains the byte authority.
// The path has no host path, credential, or access token.
func SnapshotIndexPath(workspace, snapshot string) (string, error) {
	workspaceKind, _, workspaceErr := ids.Parse(workspace)
	snapshotKind, _, snapshotErr := ids.Parse(snapshot)
	if workspaceErr != nil || workspaceKind != ids.KindWorkspace || snapshotErr != nil || snapshotKind != ids.KindSnapshot {
		return "", errs.New(errs.InvalidInput, "snapshot_index_key_invalid", "Snapshot index key 无效")
	}
	return path.Join(".unimi", "snapshot-index", "v1", workspace, snapshot+".json"), nil
}

// SnapshotIndexRecord is the small remote index item used to discover a
// candidate snapshot. It is not an authorization grant and must be refreshed
// through snapshot.present before a fetch.
type SnapshotIndexRecord struct {
	Workspace    string    `json:"workspace"`
	Snapshot     string    `json:"snapshot"`
	Revision     string    `json:"revision"`
	DigestSHA256 string    `json:"digest_sha256"`
	SizeBytes    int64     `json:"size_bytes"`
	CreatedAt    time.Time `json:"created_at"`
}

func (r SnapshotIndexRecord) Validate() error {
	workspaceKind, _, workspaceErr := ids.Parse(r.Workspace)
	snapshotKind, _, snapshotErr := ids.Parse(r.Snapshot)
	if workspaceErr != nil || workspaceKind != ids.KindWorkspace || snapshotErr != nil || snapshotKind != ids.KindSnapshot || strings.TrimSpace(r.Revision) == "" || r.SizeBytes < 0 || r.CreatedAt.IsZero() || len(r.DigestSHA256) != 64 {
		return errs.New(errs.InvalidInput, "snapshot_index_record_invalid", "Snapshot index 记录字段无效")
	}
	if _, err := hex.DecodeString(r.DigestSHA256); err != nil {
		return errs.New(errs.InvalidInput, "snapshot_index_record_invalid", "Snapshot index 摘要必须是 SHA-256")
	}
	return nil
}

func EncodeSnapshotIndex(r SnapshotIndexRecord) ([]byte, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	return json.Marshal(r)
}

// DecodeSnapshotIndex validates remote index bytes at the provider boundary.
// Invalid or oversized records must never become presence observations.
func DecodeSnapshotIndex(data []byte) (SnapshotIndexRecord, error) {
	if len(data) == 0 || len(data) > 16<<10 {
		return SnapshotIndexRecord{}, errs.New(errs.InvalidInput, "snapshot_index_record_invalid", "Snapshot index 大小无效")
	}
	var record SnapshotIndexRecord
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&record); err != nil {
		return SnapshotIndexRecord{}, errs.Wrap(err, errs.InvalidInput, "snapshot_index_record_invalid", "Snapshot index JSON 无效")
	}
	if err := record.Validate(); err != nil {
		return SnapshotIndexRecord{}, err
	}
	return record, nil
}

// RcloneServeResticArgs builds argv without a shell. append-only is explicit
// and cannot be silently weakened by a caller's environment.
func RcloneServeResticArgs(c GDriveConfig, listen string) ([]string, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(listen) == "" || strings.ContainsAny(listen, "\x00\r\n") {
		return nil, errs.New(errs.InvalidInput, "rclone_listen_invalid", "rclone 监听地址无效")
	}
	if c.Access != "append-only" {
		return nil, errs.New(errs.PermissionDenied, "gdrive_serve_requires_append_only", "rclone serve restic 只支持以仅追加权限发布仓库")
	}
	return []string{"serve", "restic", c.Remote + ":" + strings.Trim(c.Root, "/"), "--addr", listen, "--append-only"}, nil
}

func validRemoteName(value string) bool {
	if value == "" || strings.TrimSpace(value) != value || strings.ContainsAny(value, ":/\\\x00\r\n") {
		return false
	}
	for _, r := range value {
		if unicode.IsSpace(r) {
			return false
		}
	}
	return value != "." && value != ".."
}

// SnapshotIndexPresence turns a validated provider index into a cache
// observation. The node and artifact reference are supplied by the node that
// actually read the index; the index itself never grants fetch authority.
func SnapshotIndexPresence(record SnapshotIndexRecord, node, artifactRef string, observedAt time.Time, freshFor time.Duration, verified bool) (snapshot.PresenceObservation, error) {
	if err := record.Validate(); err != nil {
		return snapshot.PresenceObservation{}, err
	}
	if strings.TrimSpace(node) == "" || strings.TrimSpace(artifactRef) == "" || freshFor < 0 || observedAt.IsZero() {
		return snapshot.PresenceObservation{}, errs.New(errs.InvalidInput, "snapshot_index_presence_invalid", "Snapshot index presence 元数据无效")
	}
	presence := snapshot.Presence{Workspace: record.Workspace, Snapshot: record.Snapshot, Revision: record.Revision, Node: node, Provider: "restic", ArtifactRef: artifactRef, SizeBytes: record.SizeBytes, DigestSHA256: record.DigestSHA256, CreatedAt: record.CreatedAt}
	if err := presence.Validate(); err != nil {
		return snapshot.PresenceObservation{}, errs.Wrap(err, errs.InvalidInput, "snapshot_index_presence_invalid", "Snapshot index presence 无效")
	}
	return snapshot.PresenceObservation{Presence: presence, ObservedAt: observedAt, FreshUntil: observedAt.Add(freshFor), Verified: verified}, nil
}
