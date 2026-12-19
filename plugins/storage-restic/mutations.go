package restic

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/roles/snapshot"
)

// IntentData 是交给宿主 WorkHandle 的非秘密副作用定位信息。
type IntentData struct {
	Workspace      string `json:"workspace"`
	Snapshot       string `json:"snapshot,omitempty"`
	Location       string `json:"location"`
	SourceLocation string `json:"source_location,omitempty"`
}

// Init 初始化新仓库；其他位置必须传同 Workspace 的已初始化 seed 来复制分块参数。
func (s *Store) Init(ctx context.Context, ws string, seed *Store, w host.WorkHandle) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if _, err := s.writableRepository(ws); err != nil {
		return err
	}
	return s.initLocked(ctx, ws, seed, w)
}

func (s *Store) initLocked(ctx context.Context, ws string, seed *Store, w host.WorkHandle) error {
	if _, err := s.repository(ws); err != nil {
		return err
	}
	if w == nil {
		return workRequired()
	}
	var from *sourceRepository
	args := []string{"init", "--repository-version", "2"}
	intent := IntentData{Workspace: ws, Location: s.Location()}
	if seed != nil {
		if seed == s {
			return errs.New(errs.InvalidInput, "same_seed", "分块参数来源必须为其他存放位置")
		}
		if _, err := seed.repository(ws); err != nil {
			return err
		}
		from = &sourceRepository{seed, ws}
		args = append(args, "--copy-chunker-params")
		intent.SourceLocation = seed.Location()
	}
	a, err := w.Intent("restic.init", intent)
	if err != nil {
		return err
	}
	_, err = s.run(ctx, ws, from, "", true, args...)
	return recordOutcome(w, a, map[string]bool{"initialized": err == nil}, err)
}

// Push 以根目录内容备份（包含 .git）；先记录意图，再执行真实副作用并按标签核对回执。
func (s *Store) Push(ctx context.Context, ws, src string, meta snapshot.SnapMeta, w host.WorkHandle) (snapshot.SnapInfo, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if _, err := s.writableRepository(ws); err != nil {
		return snapshot.SnapInfo{}, err
	}
	if w == nil {
		return snapshot.SnapInfo{}, workRequired()
	}
	if meta.Workspace != ws || !validTagValue(meta.Snapshot) || (meta.Kind != "git" && meta.Kind != "plain" && meta.Kind != "hybrid") {
		return snapshot.SnapInfo{}, errs.New(errs.InvalidInput, "invalid_snapshot_metadata", "快照必须包含一致的 Workspace、编号和源头类别")
	}
	absolute, err := filepath.Abs(src)
	if err != nil {
		return snapshot.SnapInfo{}, errs.New(errs.InvalidInput, "invalid_source", "备份源路径无效")
	}
	stat, err := os.Stat(absolute)
	if err != nil || !stat.IsDir() {
		return snapshot.SnapInfo{}, errs.New(errs.InvalidInput, "source_directory_required", "备份源必须为现有目录")
	}
	tags := []string{"workspace=" + ws, "unimi=" + meta.Snapshot, "unimi-kind=" + meta.Kind}
	if meta.GitCommit != "" {
		tags = append(tags, "unimi-git="+meta.GitCommit)
	}
	for key, value := range meta.Tags {
		tags = append(tags, "meta:"+key+"="+value)
	}
	sort.Strings(tags)
	args := []string{"backup", "--quiet", "--json"}
	for _, tag := range tags {
		if !validTagValue(tag) {
			return snapshot.SnapInfo{}, errs.New(errs.InvalidInput, "invalid_snapshot_tag", "快照标签不能包含逗号、换行或 NUL")
		}
		args = append(args, "--tag", tag)
	}
	args = append(args, ".")
	if err := s.ensureInitialized(ctx, ws, w); err != nil {
		return snapshot.SnapInfo{}, err
	}
	if _, err := s.Observe(ctx, ws, meta.Snapshot); err == nil {
		return snapshot.SnapInfo{}, errs.New(errs.Conflict, "snapshot_exists", "该快照编号已存在；请先对账既有结果")
	} else if errs.Normalize(err).Code != errs.NotFound {
		return snapshot.SnapInfo{}, err
	}
	a, err := w.Intent("restic.backup", IntentData{Workspace: ws, Snapshot: meta.Snapshot, Location: s.Location()})
	if err != nil {
		return snapshot.SnapInfo{}, err
	}
	ctx, stop := workContext(ctx, w)
	defer stop()
	w.Stage("backup", nil)
	_, commandErr := s.run(ctx, ws, nil, absolute, true, args...)
	if commandErr == nil {
		native, lookupErr := s.lookup(ctx, ws, meta.Snapshot)
		if lookupErr != nil {
			commandErr = errs.New(errs.UnknownOutcome, "backup_receipt_unconfirmed", "备份退出成功但未能定位原生回执")
		} else {
			_, commandErr = s.run(ctx, ws, nil, "", true, "tag", "--add", "unimi-complete=1", native.ID)
		}
	}
	return s.finishSnapshot(ctx, ws, meta.Snapshot, w, a, commandErr)
}

func (s *Store) ensureInitialized(ctx context.Context, ws string, w host.WorkHandle) error {
	repo, err := s.repository(ws)
	if err != nil {
		return err
	}
	info, err := os.Stat(repo.Path)
	if os.IsNotExist(err) {
		return s.initLocked(ctx, ws, nil, w)
	}
	if err != nil {
		return errs.New(errs.Unavailable, "repository_path_unavailable", "无法读取仓库目录")
	}
	if !info.IsDir() {
		return errs.New(errs.Precondition, "repository_directory_required", "仓库路径必须为目录")
	}
	entries, err := os.ReadDir(repo.Path)
	if err != nil {
		return errs.New(errs.Unavailable, "repository_path_unavailable", "无法读取仓库目录")
	}
	if len(entries) == 0 {
		return s.initLocked(ctx, ws, nil, w)
	}
	if _, err := os.Stat(filepath.Join(repo.Path, "config")); os.IsNotExist(err) {
		return errs.New(errs.Precondition, "repository_incomplete", "仓库目录非空但缺少 config，拒绝覆盖现有数据")
	} else if err != nil {
		return errs.New(errs.Unavailable, "repository_config_unavailable", "无法读取仓库 config")
	}
	return nil
}

func (s *Store) finishSnapshot(ctx context.Context, ws, id string, w host.WorkHandle, a host.AttemptID, commandErr error) (snapshot.SnapInfo, error) {
	if commandErr != nil {
		return snapshot.SnapInfo{}, recordOutcome(w, a, nil, commandErr)
	}
	info, err := s.Observe(ctx, ws, id)
	if err != nil {
		unknown := errs.New(errs.UnknownOutcome, "snapshot_receipt_unconfirmed", "restic 已退出成功，标签回执尚未核实")
		unknown.SideEffect = errs.SideEffectPossible
		return snapshot.SnapInfo{}, recordOutcome(w, a, nil, unknown)
	}
	return info, recordOutcome(w, a, info, nil)
}

// CopyFrom 仅接受本组件实例；先比较真实仓库分块参数，再调用 restic copy。
func (s *Store) CopyFrom(ctx context.Context, ws, id string, src snapshot.Store, w host.WorkHandle) (snapshot.SnapInfo, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if _, err := s.writableRepository(ws); err != nil {
		return snapshot.SnapInfo{}, err
	}
	if w == nil {
		return snapshot.SnapInfo{}, workRequired()
	}
	other, ok := src.(*Store)
	if !ok || other == s {
		return snapshot.SnapInfo{}, errs.New(errs.Precondition, "restic_source_required", "补传来源必须为另一个 restic 存放位置")
	}
	info, err := other.Observe(ctx, ws, id)
	if err != nil {
		return snapshot.SnapInfo{}, err
	}
	if existing, err := s.Observe(ctx, ws, id); err == nil {
		return existing, nil
	} else if errs.Normalize(err).Code != errs.NotFound {
		return snapshot.SnapInfo{}, err
	}
	left, err := s.chunker(ctx, ws)
	if err != nil {
		return snapshot.SnapInfo{}, err
	}
	right, err := other.chunker(ctx, ws)
	if err != nil {
		return snapshot.SnapInfo{}, err
	}
	if left != right {
		return snapshot.SnapInfo{}, errs.New(errs.Precondition, "chunker_mismatch", "两个仓库的真实分块参数不同；目标初始化须复制来源参数")
	}
	a, err := w.Intent("restic.copy", IntentData{Workspace: ws, Snapshot: id, Location: s.Location(), SourceLocation: other.Location()})
	if err != nil {
		return snapshot.SnapInfo{}, err
	}
	ctx, stop := workContext(ctx, w)
	defer stop()
	w.Stage("copy", nil)
	_, commandErr := s.run(ctx, ws, &sourceRepository{other, ws}, "", true, "copy", snapshotNativeID(info.NativeID))
	return s.finishSnapshot(ctx, ws, id, w, a, commandErr)
}

func (s *Store) chunker(ctx context.Context, ws string) (string, error) {
	data, err := s.run(ctx, ws, nil, "", false, "cat", "config", "--no-lock")
	if err != nil {
		return "", err
	}
	var config resticChunkerConfig
	if json.Unmarshal(data, &config) != nil {
		return "", invalidJSON()
	}
	return config.canonical()
}

// resticChunkerConfig contains every repository setting that affects the
// content-defined chunk boundaries used by `restic copy`. Comparing only the
// polynomial is unsafe: repositories with different min/max sizes may emit
// different pack objects even when their polynomial matches.
type resticChunkerConfig struct {
	Polynomial string `json:"chunker_polynomial"`
	MinSize    int64  `json:"chunker_min_size"`
	MaxSize    int64  `json:"chunker_max_size"`
}

func (c resticChunkerConfig) canonical() (string, error) {
	if c.Polynomial == "" || (c.MinSize != 0 && c.MinSize < 0) || (c.MaxSize != 0 && c.MaxSize < c.MinSize) {
		return "", invalidJSON()
	}
	// restic 0.18 的 cat config 只公开 polynomial；缺省的 min/max 由
	// restic 固定，因此用明确标记保留“缺省参数”这一事实，避免把它
	// 误当成另一套可复制的分块参数。
	min, max := c.MinSize, c.MaxSize
	if min == 0 && max == 0 {
		return c.Polynomial + ":default", nil
	}
	if min == 0 || max == 0 {
		return "", invalidJSON()
	}
	return c.Polynomial + ":" + strconv.FormatInt(min, 10) + ":" + strconv.FormatInt(max, 10), nil
}

// Restore 恢复到显式目录；调用者负责确定目标可覆盖范围与权限。
func (s *Store) Restore(ctx context.Context, ws, id, dst string, w host.WorkHandle) error {
	if w == nil {
		return workRequired()
	}
	if !filepath.IsAbs(dst) {
		return errs.New(errs.InvalidInput, "absolute_restore_target_required", "恢复目标必须是绝对路径")
	}
	info, err := s.Observe(ctx, ws, id)
	if err != nil {
		return err
	}
	a, err := w.Intent("restic.restore", IntentData{Workspace: ws, Snapshot: id, Location: s.Location()})
	if err != nil {
		return err
	}
	ctx, stop := workContext(ctx, w)
	defer stop()
	w.Stage("restore", nil)
	_, err = s.run(ctx, ws, nil, "", true, "restore", snapshotNativeID(info.NativeID), "--target", dst, "--verify", "--no-lock")
	return recordOutcome(w, a, map[string]bool{"restored": err == nil}, err)
}

// RestoreNative 从固定的 restic 对象读取到 Core 的临时目录。
func (s *Store) RestoreNative(ctx context.Context, ws, nativeID, dst string) error {
	if !filepath.IsAbs(dst) {
		return errs.New(errs.InvalidInput, "absolute_restore_target_required", "恢复目标必须是绝对路径")
	}
	id, ok := strings.CutPrefix(nativeID, "restic:")
	if !ok || len(id) != 64 {
		return errs.New(errs.InvalidInput, "invalid_native_snapshot_id", "需要完整的 restic 快照编号")
	}
	if _, err := hex.DecodeString(id); err != nil {
		return errs.New(errs.InvalidInput, "invalid_native_snapshot_id", "需要完整的 restic 快照编号")
	}
	_, err := s.run(ctx, ws, nil, "", false, "restore", id, "--target", dst, "--verify", "--no-lock")
	return err
}

var _ snapshot.ImmutableRestorer = (*Store)(nil)

// Forget 只移除快照索引；不会执行 prune 或回收数据包。
func (s *Store) Forget(ctx context.Context, ws, id string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	repo, err := s.writableRepository(ws)
	if err != nil {
		return err
	}
	if repo.Access == "append-only" {
		return errs.New(errs.PermissionDenied, "repository_append_only", "append-only restic 存放位置禁止删除快照")
	}
	info, err := s.lookup(ctx, ws, id)
	if err != nil {
		if errs.Normalize(err).Code == errs.NotFound {
			return nil
		}
		return err
	}
	_, err = s.run(ctx, ws, nil, "", true, "forget", info.ID)
	return err
}

func recordOutcome(w host.WorkHandle, a host.AttemptID, result any, err error) error {
	if outcomeErr := w.Outcome(a, result, err); outcomeErr != nil {
		e := errs.New(errs.UnknownOutcome, "outcome_persistence_failed", "外部尝试结果未成功持久化，必须对账")
		e.SideEffect = errs.SideEffectPossible
		return e
	}
	return err
}
func workRequired() error {
	return errs.New(errs.Precondition, "work_required", "写入或恢复快照必须提供宿主 WorkHandle")
}
func workContext(ctx context.Context, w host.WorkHandle) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		select {
		case <-w.Cancelled():
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}
