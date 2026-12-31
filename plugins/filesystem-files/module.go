// Package files 提供限定在显式本机根目录内的 source.access@1 实现，并由
// trusted server 装配 replica.materializer@1 的 provider slot。
package files

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/manifest"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/contract/roles/replica"
	"github.com/wqfc09/unimi/core/contract/roles/source"
)

// Module 是绑定到一个显式配置根目录的本机文件插件。
type Module struct {
	root     *os.Root
	rootPath string
	writeMu  sync.Mutex
	incoming *incomingTransfer
	closeMu  sync.Mutex
	closed   bool
	replica  *replicaSlot
}

// New 打开指定根目录；调用方必须显式提供路径，不会默认开放全机文件。
func New(rootPath string) (*Module, error) {
	if rootPath == "" {
		return nil, errs.New(errs.InvalidInput, "root_required", "必须配置本机文件根目录")
	}
	absolute, err := filepath.Abs(rootPath)
	if err != nil {
		return nil, errs.Wrap(err, errs.InvalidInput, "invalid_root", "本机文件根目录无效")
	}
	absolute = filepath.Clean(absolute)
	root, err := os.OpenRoot(absolute)
	if err != nil {
		return nil, fileError(context.Background(), err, errs.SideEffectNone)
	}
	info, err := root.Stat(".")
	if err != nil {
		_ = root.Close()
		return nil, fileError(context.Background(), err, errs.SideEffectNone)
	}
	if !info.IsDir() {
		_ = root.Close()
		return nil, errs.New(errs.InvalidInput, "root_not_directory", "本机文件根目录必须是目录")
	}
	return &Module{root: root, rootPath: absolute, replica: &replicaSlot{}}, nil
}

func (*Module) Manifest() manifest.Manifest {
	return manifest.Manifest{
		ID: "files", Version: "0.1.0", Contract: manifest.ContractMajor, Kind: manifest.Builtin, Category: manifest.CategoryStorage, Tier: manifest.TierL2,
		Provides:   map[string]manifest.Provision{source.Role: {Version: source.Version}, replica.Role: {Version: replica.Version, Multi: true}},
		Operations: []string{"fs.stat", "fs.list", "fs.read", "fs.read_batch", "fs.search", "fs.write", "fs.edit", "fs.excerpt", "fs.transfer_read", "fs.transfer_write"},
	}
}

// Provision 注册 source.access 与同步文件操作。
func (m *Module) Provision(ctx context.Context, h host.Host) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	if m.replica == nil {
		m.replica = &replicaSlot{}
	}
	if err := h.ProvideRole(source.Role, source.Source(m)); err != nil {
		return err
	}
	if err := h.ProvideRole(replica.Role, m.replica); err != nil {
		return err
	}
	defs := []op.Def{
		{Name: "fs.stat", Summary: "读取根目录内路径的元数据", Risk: op.RiskRead, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Input: StatInput{}, Output: source.Info{}, Handler: m.handleStat},
		{Name: "fs.list", Summary: "列举根目录内目录项", Risk: op.RiskRead, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Input: ListInput{}, Output: []source.Info{}, Handler: m.handleList},
		{Name: "fs.read", Summary: "读取根目录内的 UTF-8 文本", Risk: op.RiskRead, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisAlways, Input: ReadInput{}, Output: ReadOutput{}, Handler: m.handleRead},
		{Name: "fs.read_batch", Summary: "批量读取根目录内的 UTF-8 文本", Risk: op.RiskRead, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisAlways, Input: ReadBatchInput{}, Output: ReadBatchOutput{}, Handler: m.handleReadBatch},
		{Name: "fs.search", Summary: "在根目录内搜索 UTF-8 文本", Risk: op.RiskRead, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisAlways, Input: SearchInput{}, Output: SearchOutput{}, Handler: m.handleSearch},
		{Name: "fs.write", Summary: "按当前 revision 写入 UTF-8 文本", Risk: op.RiskWrite, Mode: op.ModeSync, Idempotency: op.IdemNone, Visibility: op.VisAlways, Input: WriteInput{}, Output: source.Info{}, Handler: m.handleWrite},
		{Name: "fs.edit", Summary: "按工作区文件版本替换唯一匹配的原文", Risk: op.RiskWrite, Mode: op.ModeSync, Idempotency: op.IdemNone, Visibility: op.VisSearch, Input: EditInput{}, Output: source.Info{}, Handler: m.handleEdit},
		{Name: "fs.excerpt", Summary: "按行读取工作区文件片段，最多 16 KiB", Risk: op.RiskRead, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Input: ExcerptInput{}, Output: ExcerptOutput{}, Handler: m.handleExcerpt},
		{Name: "fs.transfer_read", Summary: "按源文件版本读取二进制分块", Risk: op.RiskRead, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Input: TransferReadInput{}, Output: TransferBlock{}, Handler: m.handleTransferRead},
		{Name: "fs.transfer_write", Summary: "按目标版本接收二进制分块并在收齐后替换", Risk: op.RiskWrite, Mode: op.ModeSync, Idempotency: op.IdemNone, Visibility: op.VisSearch, Input: TransferWriteInput{}, Output: TransferReceipt{}, Handler: func(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
			caller, err := h.Caller(ctx)
			if err != nil {
				return nil, err
			}
			return m.receiveBlock(ctx, caller, args.(TransferWriteInput))
		}},
	}
	for _, def := range defs {
		if err := h.RegisterOp(def); err != nil {
			return err
		}
	}
	return nil
}

func (m *Module) Capabilities() []host.Capability {
	capabilities := []host.Capability{{Name: source.Role + "@" + source.Version, Ready: true}}
	if m.replica == nil {
		return append(capabilities, host.Capability{Name: replica.Role + "@" + replica.Version, Ready: false, Reason: "Replica provider 尚未完成可信装配"})
	}
	return append(capabilities, m.replica.Capabilities()...)
}

// BindReplicaMaterializer is called by the trusted server assembly after the
// snapshot role and CheckoutManager have been constructed.
func (m *Module) BindReplicaMaterializer(provider replica.Provider) error {
	if m.replica == nil {
		m.replica = &replicaSlot{}
	}
	return m.replica.bind(provider)
}

// Close 关闭根目录句柄；多次关闭安全。
func (m *Module) Close(context.Context) error {
	m.closeMu.Lock()
	defer m.closeMu.Unlock()
	if m.closed {
		return nil
	}
	m.closed = true
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	m.discardTransfer()
	if err := m.root.Close(); err != nil {
		return fileError(context.Background(), err, errs.SideEffectNone)
	}
	return nil
}

func contextError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return errs.Wrap(err, errs.Timeout, "deadline_exceeded", "文件操作超过时限")
		}
		return errs.Wrap(err, errs.Cancelled, "cancelled", "文件操作已取消")
	}
	return nil
}

func fileError(ctx context.Context, err error, sideEffect errs.SideEffect) error {
	if contextErr := contextError(ctx); contextErr != nil {
		return contextErr
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return errs.Wrap(err, errs.NotFound, "not_found", "本机路径不存在")
	case errors.Is(err, fs.ErrPermission) || os.IsPermission(err) || rootEscapeError(err):
		return errs.Wrap(err, errs.PermissionDenied, "outside_root_or_permission_denied", "本机路径超出配置根目录或无权访问")
	default:
		standard := errs.Wrap(err, errs.Internal, "file_io_error", "本机文件操作失败")
		standard.SideEffect = sideEffect
		return standard
	}
}

// rootEscapeError 识别 os.Root 的越界错误；标准库尚未导出对应 sentinel。
func rootEscapeError(err error) bool {
	var pathErr *os.PathError
	return errors.As(err, &pathErr) && pathErr.Err.Error() == "path escapes from parent"
}

func invalidPath() error {
	return errs.New(errs.InvalidInput, "invalid_path", "路径必须是配置根目录内的相对路径或根目录下的本机绝对路径")
}

func conflict() error {
	return errs.New(errs.Conflict, "revision_mismatch", "文件版本已变化，请重新读取后再写入")
}

var _ host.Module = (*Module)(nil)
var _ source.Source = (*Module)(nil)
