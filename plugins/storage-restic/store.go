// Package restic 通过真实 restic 子进程实现 snapshot.store@1。
package restic

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/manifest"
	"github.com/wqfc09/unimi/core/contract/roles/secret"
	"github.com/wqfc09/unimi/core/contract/roles/snapshot"
)

// Repository 显式绑定一个 Workspace 的仓库及秘密引用；不接收密码明文。
type Repository struct {
	Path        string
	PasswordRef string
	OAuthRef    string
	Route       string
	// Access declares the remote capability. Empty means the legacy local
	// behavior; read and append-only are the supported remote declarations.
	Access string
}

// Config 是本机阶段的构造参数；不自行写入产品配置或数据库。
type Config struct {
	PluginID     string
	Binary       string
	Location     string
	Access       string
	Repositories map[string]Repository
}

// Store 是一个存放位置；各 Workspace 独立仓库，写操作在本实例内串行。
type Store struct {
	config    Config
	secrets   host.SecretReader
	writeMu   sync.Mutex
	transfers transferCache
}

var pluginIDPattern = regexp.MustCompile(`^[a-z][a-z0-9]*(?:-[a-z0-9]+)*$`)

// New 仅校验显式配置；初始化仓库必须另行调用 Init。
func New(config Config, secrets host.SecretReader) (*Store, error) {
	if config.PluginID == "" {
		config.PluginID = "restic"
	}
	if !pluginIDPattern.MatchString(config.PluginID) {
		return nil, errs.New(errs.InvalidInput, "invalid_plugin_id", "插件实例编号必须以小写字母开头，并以单个连字符分隔字母数字段")
	}
	if runtime.GOOS == "windows" {
		return nil, errs.New(errs.Unavailable, "password_fd_unsupported", "本机 restic 密码管道暂支持 macOS 与 Linux")
	}
	if !filepath.IsAbs(config.Binary) || config.Location == "" || (config.Access != "direct" && config.Access != "restore") || len(config.Repositories) == 0 {
		return nil, errs.New(errs.InvalidInput, "invalid_restic_config", "必须提供 restic 绝对路径、位置、访问类别、仓库和秘密读取能力")
	}
	info, err := os.Stat(config.Binary)
	if err != nil || info.IsDir() || info.Mode()&0111 == 0 {
		return nil, errs.New(errs.Unavailable, "restic_binary_unavailable", "restic 二进制不可执行")
	}
	repositories := make(map[string]Repository, len(config.Repositories))
	identities := []repositoryIdentity{}
	for ws, repo := range config.Repositories {
		if !validTagValue(ws) || !validRepositoryRef(repo.Path) || !strings.HasPrefix(repo.PasswordRef, "secret://") || repo.Access != "" && repo.Access != "read" && repo.Access != "append-only" || repo.Route != "" && repo.Route != "direct" && repo.Route != "tailscale" && repo.Route != "cf-tunnel" || repo.OAuthRef != "" && !validSecretRef(repo.OAuthRef) {
			return nil, errs.New(errs.InvalidInput, "invalid_repository", "Workspace 仓库必须为本机绝对路径或受控 restic 远端引用，并使用 secret:// 密码引用")
		}
		if isRemoteRepository(repo.Path) {
			if repo.Access != "read" && repo.Access != "append-only" {
				return nil, errs.New(errs.InvalidInput, "remote_repository_access_required", "远端 restic 仓库必须显式声明 read 或 append-only")
			}
			repositories[ws] = repo
			continue
		}
		identity, err := identifyRepository(repo.Path)
		if err != nil {
			return nil, err
		}
		for _, existing := range identities {
			if identity.path == existing.path || (identity.suffix == existing.suffix && os.SameFile(identity.ancestor, existing.ancestor)) {
				return nil, errs.New(errs.InvalidInput, "shared_repository", "每个 Workspace 必须使用独立仓库")
			}
		}
		identities = append(identities, identity)
		repo.Path = identity.path
		repositories[ws] = repo
	}
	config.Repositories = repositories
	return &Store{config: config, secrets: secrets}, nil
}

func (s *Store) writableRepository(ws string) (Repository, error) {
	repo, err := s.repository(ws)
	if err != nil {
		return Repository{}, err
	}
	if repo.Access == "read" {
		return Repository{}, errs.New(errs.PermissionDenied, "repository_read_only", "该 restic 存放位置是只读的")
	}
	return repo, nil
}

func isRemoteRepository(ref string) bool {
	for _, prefix := range []string{"rest:", "rclone:", "sftp:", "s3:", "gs:", "azure:"} {
		if strings.HasPrefix(ref, prefix) {
			return true
		}
	}
	return false
}

func validRepositoryRef(ref string) bool {
	if ref == "" || strings.ContainsAny(ref, "\x00\r\n") {
		return false
	}
	return filepath.IsAbs(ref) || isRemoteRepository(ref)
}

func validSecretRef(ref string) bool {
	return strings.HasPrefix(ref, "secret://") && !strings.ContainsAny(ref, " \t\r\n\x00")
}

type repositoryIdentity struct {
	path     string
	ancestor os.FileInfo
	suffix   string
}

// identifyRepository 对尚未创建的仓库解析最近已有父目录，保留其下待创建路径。
func identifyRepository(repositoryPath string) (repositoryIdentity, error) {
	ancestorPath := filepath.Clean(repositoryPath)
	missing := []string{}
	for {
		info, err := os.Stat(ancestorPath)
		if err == nil {
			if !info.IsDir() {
				return repositoryIdentity{}, errs.New(errs.InvalidInput, "repository_directory_required", "仓库及其已有父路径必须为目录")
			}
			resolved, err := filepath.EvalSymlinks(ancestorPath)
			if err != nil {
				return repositoryIdentity{}, errs.New(errs.InvalidInput, "invalid_repository_path", "无法解析仓库路径的真实目录")
			}
			suffix := filepath.Join(missing...)
			return repositoryIdentity{path: filepath.Join(resolved, suffix), ancestor: info, suffix: suffix}, nil
		}
		if !os.IsNotExist(err) {
			return repositoryIdentity{}, errs.New(errs.InvalidInput, "invalid_repository_path", "无法读取仓库路径的已有目录")
		}
		missing = append([]string{filepath.Base(ancestorPath)}, missing...)
		ancestorPath = filepath.Dir(ancestorPath)
	}
}

func (s *Store) Location() string { return s.config.Location }
func (s *Store) Access() string   { return s.config.Access }

func (s *Store) Manifest() manifest.Manifest {
	refs := map[string]bool{}
	for _, repo := range s.config.Repositories {
		refs[repo.PasswordRef] = true
	}
	list := make([]string, 0, len(refs))
	for ref := range refs {
		list = append(list, ref)
	}
	sort.Strings(list)
	return manifest.Manifest{ID: s.config.PluginID, Version: "0.1.0", Contract: manifest.ContractMajor, Kind: manifest.Builtin, Category: manifest.CategoryStorage, Tier: manifest.TierL2,
		Requires: map[string]string{secret.Role: secret.Version},
		Provides: map[string]manifest.Provision{snapshot.Role: {Version: snapshot.Version, Multi: true}}, SecretRefs: list,
		Platforms: []string{"darwin", "linux"}}
}

func (s *Store) Provision(_ context.Context, h host.Host) error {
	s.secrets = h.Secrets()
	return h.ProvideRole(snapshot.Role, snapshot.Store(s))
}
func (*Store) Capabilities() []host.Capability {
	return []host.Capability{{Name: snapshot.Role + "@" + snapshot.Version, Ready: true}}
}
func (s *Store) Close(context.Context) error { return s.transfers.clear(time.Time{}) }

func (s *Store) repository(ws string) (Repository, error) {
	repo, ok := s.config.Repositories[ws]
	if !ok {
		return Repository{}, errs.New(errs.NotFound, "workspace_repository_not_found", "此位置未配置该 Workspace 仓库")
	}
	return repo, nil
}

func validTagValue(value string) bool {
	return value != "" && !strings.ContainsAny(value, ",\x00\r\n")
}

type nativeSnapshot struct {
	ID      string    `json:"id"`
	Time    time.Time `json:"time"`
	Tags    []string  `json:"tags"`
	Summary *struct {
		TotalBytes int64 `json:"total_bytes_processed"`
	} `json:"summary"`
}

func (s *Store) snapshots(ctx context.Context, ws string) ([]nativeSnapshot, error) {
	if _, err := s.repository(ws); err != nil {
		return nil, err
	}
	data, err := s.run(ctx, ws, nil, "", false, "snapshots", "--json", "--no-lock", "--tag", "workspace="+ws)
	if err != nil {
		return nil, err
	}
	var result []nativeSnapshot
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, invalidJSON()
	}
	return result, nil
}

func snapshotID(n nativeSnapshot, ws string) (string, error) {
	workspace, id := "", ""
	for _, tag := range n.Tags {
		if strings.HasPrefix(tag, "workspace=") {
			if workspace != "" {
				return "", ambiguous()
			}
			workspace = strings.TrimPrefix(tag, "workspace=")
		}
		if strings.HasPrefix(tag, "unimi=") {
			if id != "" {
				return "", ambiguous()
			}
			id = strings.TrimPrefix(tag, "unimi=")
		}
	}
	if workspace != ws {
		return "", ambiguous()
	}
	return id, nil
}

func nativeInfo(n nativeSnapshot, id string) (snapshot.SnapInfo, error) {
	complete := false
	for _, tag := range n.Tags {
		if tag == "unimi-complete=1" {
			complete = true
		}
	}
	if !complete {
		e := errs.New(errs.UnknownOutcome, "snapshot_completion_unconfirmed", "快照存在但没有成功完成标记，不能确认备份完整")
		e.SideEffect = errs.SideEffectPossible
		return snapshot.SnapInfo{}, e
	}
	if len(n.ID) != 64 || n.Time.IsZero() || n.Summary == nil {
		return snapshot.SnapInfo{}, errs.New(errs.Precondition, "snapshot_metadata_missing", "restic 快照缺少完整元数据；要求 restic 0.17+ 产生的快照")
	}
	return snapshot.SnapInfo{Snapshot: id, NativeID: "restic:" + n.ID, Size: n.Summary.TotalBytes, CreatedAt: n.Time}, nil
}

// List 只返回同时具有准确 Workspace 与 Unimi 标签的快照。
func (s *Store) List(ctx context.Context, ws string) ([]snapshot.SnapInfo, error) {
	native, err := s.snapshots(ctx, ws)
	if err != nil {
		return nil, err
	}
	result := []snapshot.SnapInfo{}
	seen := map[string]bool{}
	for _, n := range native {
		id, err := snapshotID(n, ws)
		if err != nil {
			return nil, err
		}
		if id == "" {
			continue
		}
		if seen[id] {
			return nil, ambiguous()
		}
		seen[id] = true
		info, err := nativeInfo(n, id)
		if err != nil {
			return nil, err
		}
		result = append(result, info)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].CreatedAt.Before(result[j].CreatedAt) })
	return result, nil
}

// Observe 对账一个精确标签；缺失只说明当前不可见，不能证明历史尝试从未执行。
func (s *Store) Observe(ctx context.Context, ws, id string) (snapshot.SnapInfo, error) {
	native, err := s.lookup(ctx, ws, id)
	if err != nil {
		return snapshot.SnapInfo{}, err
	}
	return nativeInfo(native, id)
}

func (s *Store) lookup(ctx context.Context, ws, id string) (nativeSnapshot, error) {
	if !validTagValue(id) {
		return nativeSnapshot{}, errs.New(errs.InvalidInput, "invalid_snapshot_id", "必须提供有效快照编号")
	}
	list, err := s.snapshots(ctx, ws)
	if err != nil {
		return nativeSnapshot{}, err
	}
	var found *nativeSnapshot
	for _, n := range list {
		candidate, err := snapshotID(n, ws)
		if err != nil {
			return nativeSnapshot{}, err
		}
		if candidate != id {
			continue
		}
		if found != nil {
			return nativeSnapshot{}, ambiguous()
		}
		copy := n
		found = &copy
	}
	if found == nil {
		return nativeSnapshot{}, errs.New(errs.NotFound, "snapshot_not_found", "此位置没有该快照")
	}
	return *found, nil
}

func ambiguous() error {
	return errs.New(errs.Conflict, "ambiguous_snapshot_tags", "仓库中的 Workspace 或快照标签重复，无法确定唯一结果")
}
func invalidJSON() error {
	return errs.New(errs.Internal, "invalid_restic_json", "restic 返回了无法解析的结构化结果")
}

var _ snapshot.Store = (*Store)(nil)
var _ host.Module = (*Store)(nil)
