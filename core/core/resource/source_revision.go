package resource

import (
	"context"
	"errors"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/roles/snapshot"
)

// SourceRevision returns a deterministic content revision for a local plain
// workspace. It reads the authoritative source tree directly, including file
// bytes and symlink targets, so a plain workspace is not treated as unchanged
// merely because its resource version has not advanced.
func (m *Manager) SourceRevision(ctx context.Context, workspace string) (string, error) {
	w, err := m.Workspace(ctx, workspace)
	if err != nil {
		return "", err
	}
	if m.source == nil || m.source.Kind() != "local" || w.SourceKind != "local" || w.SourcePath == "" {
		return "", errs.New(errs.Precondition, "source_revision_unavailable", "当前工作区没有可读取的本机权威源")
	}
	root, err := canonicalPath(w.SourcePath)
	if err != nil {
		return "", err
	}
	if m.realRoot == "" || !inside(m.realRoot, root) {
		return "", errs.New(errs.PermissionDenied, "outside_root", "工作区源目录超出显式本机根")
	}
	return sourceTreeRevision(ctx, root)
}

func sourceTreeRevision(ctx context.Context, root string) (string, error) {
	revision, err := snapshot.ContentRevision(ctx, root)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return "", errs.Wrap(err, errs.Cancelled, "cancelled", "源目录读取已取消")
		}
		return "", errs.Wrap(err, errs.Unavailable, "source_revision_unavailable", "无法读取本机权威源目录")
	}
	return revision, nil
}
