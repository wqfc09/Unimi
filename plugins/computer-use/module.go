// Package computeruse 通过节点系统的辅助功能接口访问显式授权的桌面应用。
package computeruse

import (
	"context"
	"strings"
	"unicode/utf8"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/manifest"
	"github.com/wqfc09/unimi/core/contract/op"
)

const ID = "computer-use"

type Config struct {
	AllowedApps []string
	Authorize   func(context.Context) error
}

type Module struct {
	allowed   map[string]struct{}
	authorize func(context.Context) error
	native    backend
}

type backend interface {
	ready() error
	inspect(InspectInput) (InspectOutput, error)
	click(ClickInput) error
	typeText(TypeInput) error
}

type InspectInput struct {
	AppID      string `json:"app_id"`
	Identifier string `json:"identifier,omitempty"`
}

type ClickInput struct {
	AppID      string `json:"app_id"`
	Identifier string `json:"identifier"`
}

type TypeInput struct {
	AppID      string `json:"app_id"`
	Identifier string `json:"identifier"`
	Text       string `json:"text"`
}

type InspectOutput struct {
	AppID     string    `json:"app_id"`
	Controls  []Control `json:"controls"`
	Truncated bool      `json:"truncated,omitempty"`
}

type Control struct {
	Identifier string  `json:"identifier"`
	Role       string  `json:"role"`
	Label      string  `json:"label,omitempty"`
	Value      *string `json:"value,omitempty"`
}

type ActionOutput struct {
	AppID      string `json:"app_id"`
	Identifier string `json:"identifier"`
	Applied    bool   `json:"applied"`
}

func New(config Config) (*Module, error) {
	if config.Authorize == nil || len(config.AllowedApps) == 0 {
		return nil, errs.New(errs.InvalidInput, "desktop_config_required", "桌面操作需要可信调用者校验与显式允许的应用")
	}
	allowed := make(map[string]struct{}, len(config.AllowedApps))
	for _, appID := range config.AllowedApps {
		if appID == "" || len(appID) > 255 || strings.TrimSpace(appID) != appID || !utf8.ValidString(appID) || strings.ContainsRune(appID, 0) {
			return nil, errs.New(errs.InvalidInput, "desktop_app_invalid", "桌面应用需要精确的应用标识")
		}
		if _, exists := allowed[appID]; exists {
			return nil, errs.New(errs.InvalidInput, "desktop_app_duplicate", "桌面应用允许列表包含重复标识")
		}
		allowed[appID] = struct{}{}
	}
	return &Module{allowed: allowed, authorize: config.Authorize, native: newBackend()}, nil
}

func (*Module) Manifest() manifest.Manifest {
	return manifest.Manifest{
		ID: ID, Version: "0.1.0", Contract: manifest.ContractMajor, Kind: manifest.Builtin,
		Label: "桌面操作", Category: manifest.CategoryUtility, Tier: manifest.TierL3,
		Platforms: []string{"darwin", "linux"}, Operations: []string{"desktop.inspect", "desktop.click", "desktop.type"},
	}
}

func (m *Module) Provision(_ context.Context, h host.Host) error {
	for _, definition := range m.operations() {
		if err := h.RegisterOp(definition); err != nil {
			return err
		}
	}
	return nil
}

func (m *Module) Capabilities() []host.Capability {
	capability := host.Capability{Name: "desktop"}
	if m.native == nil {
		capability.Reason = "桌面操作未装配"
	} else if err := m.native.ready(); err != nil {
		capability.Reason = errs.Normalize(err).Message
	} else {
		capability.Ready = true
	}
	return []host.Capability{capability}
}

func (*Module) Close(context.Context) error { return nil }

func (m *Module) operations() []op.Def {
	return []op.Def{
		{Name: "desktop.inspect", Summary: "查看已授权桌面应用中带标识的控件", Risk: op.RiskRead, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Input: InspectInput{}, Output: InspectOutput{}, Handler: m.inspect},
		{Name: "desktop.click", Summary: "点击已授权应用中的指定控件", Risk: op.RiskWrite, Mode: op.ModeSync, Idempotency: op.IdemNone, Visibility: op.VisSearch, Input: ClickInput{}, Output: ActionOutput{}, Handler: m.click},
		{Name: "desktop.type", Summary: "替换已授权应用中指定文本控件的内容", Risk: op.RiskWrite, Mode: op.ModeSync, Idempotency: op.IdemNone, Visibility: op.VisSearch, Input: TypeInput{}, Output: ActionOutput{}, Handler: m.typeText},
	}
}

func (m *Module) checkTarget(ctx context.Context, appID, identifier string, requireIdentifier bool) error {
	if err := m.authorize(ctx); err != nil {
		return err
	}
	if _, ok := m.allowed[appID]; !ok {
		return errs.New(errs.PermissionDenied, "desktop_app_denied", "桌面应用未列入当前节点的允许列表")
	}
	if (requireIdentifier && identifier == "") || len(identifier) > 256 || !utf8.ValidString(identifier) || strings.ContainsRune(identifier, 0) {
		return errs.New(errs.InvalidInput, "desktop_identifier_invalid", "需要有效的辅助功能控件标识")
	}
	if err := ctx.Err(); err != nil {
		return errs.Wrap(err, errs.Cancelled, "desktop_cancelled", "桌面操作已取消")
	}
	return m.native.ready()
}

func (m *Module) inspect(ctx context.Context, raw any, _ host.WorkHandle) (any, error) {
	in := raw.(InspectInput)
	if err := m.checkTarget(ctx, in.AppID, in.Identifier, false); err != nil {
		return nil, err
	}
	return m.native.inspect(in)
}

func (m *Module) click(ctx context.Context, raw any, _ host.WorkHandle) (any, error) {
	in := raw.(ClickInput)
	if err := m.checkTarget(ctx, in.AppID, in.Identifier, true); err != nil {
		return nil, err
	}
	if err := m.native.click(in); err != nil {
		return nil, err
	}
	return ActionOutput{AppID: in.AppID, Identifier: in.Identifier, Applied: true}, nil
}

func (m *Module) typeText(ctx context.Context, raw any, _ host.WorkHandle) (any, error) {
	in := raw.(TypeInput)
	if err := m.checkTarget(ctx, in.AppID, in.Identifier, true); err != nil {
		return nil, err
	}
	if len(in.Text) > 4096 || !utf8.ValidString(in.Text) || strings.ContainsRune(in.Text, 0) {
		return nil, errs.New(errs.InvalidInput, "desktop_text_invalid", "桌面文本需为不含空字符且不超过 4096 字节的 UTF-8")
	}
	if err := m.native.typeText(in); err != nil {
		return nil, err
	}
	return ActionOutput{AppID: in.AppID, Identifier: in.Identifier, Applied: true}, nil
}

var _ host.Module = (*Module)(nil)
