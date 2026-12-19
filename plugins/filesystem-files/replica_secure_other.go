//go:build !darwin && !linux

package files

import (
	"errors"
	"os"
)

var errReplicaNoFollowUnsupported = errors.New("no-follow filesystem operations are unsupported on this platform")

// Unsupported platforms are not advertised by the restic provider. Keep the
// package buildable for Core tooling, but reject every filesystem operation so
// callers cannot accidentally treat a symlink-following fallback as secure.
func openNoFollowPath(root, relative string, flags int, perm uint32) (*os.File, error) {
	return nil, errReplicaNoFollowUnsupported
}

func openNoFollowDir(root, relative string) (*os.File, error) {
	return nil, errReplicaNoFollowUnsupported
}

func mkdirNoFollowDir(root, relative string, perm uint32) error {
	return errReplicaNoFollowUnsupported
}

func mkdirNoFollowDirExclusive(root, relative string, perm uint32) error {
	return errReplicaNoFollowUnsupported
}

func removeNoFollowPath(root, relative string) error {
	return errReplicaNoFollowUnsupported
}

func removeNoFollowTree(root, relative string) error {
	return errReplicaNoFollowUnsupported
}
