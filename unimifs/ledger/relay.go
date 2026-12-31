package ledger

import (
	"context"

	"github.com/wqfc09/unimi/unimifs/view"
)

// Relay 只接受所有者指定的固定版本和独立中转路径，不改变分支头。
func (s *Store) Relay(ctx context.Context, owner Binding, id, dest string) (view.Version, error) {
	if err := owner.check(); err != nil {
		return view.Version{}, err
	}
	if owner.Principal != s.owner {
		return view.Version{}, ErrDenied
	}
	if err := s.checkDest(dest); err != nil {
		return view.Version{}, err
	}
	v, err := s.revision(ctx, id)
	if err != nil {
		return view.Version{}, err
	}
	if err = view.Relay(ctx, s.object(id), dest, s.spec, v); err != nil {
		return view.Version{}, err
	}
	return v, nil
}
