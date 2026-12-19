//go:build !linux && (!darwin || !cgo)

package computeruse

import "github.com/wqfc09/unimi/core/contract/errs"

type unavailableBackend struct{}

func newBackend() backend { return unavailableBackend{} }

func (unavailableBackend) ready() error {
	return errs.New(errs.Unavailable, "desktop_backend_unavailable", "此构建没有可用的原生桌面后端")
}

func (b unavailableBackend) inspect(InspectInput) (InspectOutput, error) {
	return InspectOutput{}, b.ready()
}

func (b unavailableBackend) click(ClickInput) error   { return b.ready() }
func (b unavailableBackend) typeText(TypeInput) error { return b.ready() }
