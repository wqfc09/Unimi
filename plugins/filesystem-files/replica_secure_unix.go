//go:build darwin || linux

package files

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// openNoFollowPath resolves a relative path one component at a time from a
// directory file descriptor. Both intermediate directories and the final
// entry reject symlinks, so a concurrent rename cannot redirect the open to a
// different tree.
func openNoFollowPath(root, relative string, flags int, perm uint32) (*os.File, error) {
	parts, err := safeRelativeParts(relative)
	if err != nil {
		return nil, err
	}
	rootFD, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	current := rootFD
	for i, part := range parts {
		openFlags := unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
		openPerm := uint32(0)
		if i == len(parts)-1 {
			openFlags = flags | unix.O_NOFOLLOW | unix.O_CLOEXEC
			openPerm = perm
		}
		next, openErr := unix.Openat(current, part, openFlags, openPerm)
		if openErr != nil {
			_ = unix.Close(current)
			return nil, openErr
		}
		_ = unix.Close(current)
		current = next
	}
	if len(parts) == 0 {
		_ = unix.Close(rootFD)
		return nil, errors.New("path must contain an entry")
	}
	return os.NewFile(uintptr(current), filepath.Join(append([]string{root}, parts...)...)), nil
}

func openNoFollowDir(root, relative string) (*os.File, error) {
	if relative == "" {
		fd, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return nil, err
		}
		return os.NewFile(uintptr(fd), root), nil
	}
	return openNoFollowPath(root, relative, unix.O_RDONLY|unix.O_DIRECTORY, 0)
}

func mkdirNoFollowDir(root, relative string, perm uint32) error {
	parts, err := safeRelativeParts(relative)
	if err != nil {
		return err
	}
	rootFD, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	current := rootFD
	for _, part := range parts {
		next, openErr := unix.Openat(current, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if openErr != nil {
			if !errors.Is(openErr, unix.ENOENT) {
				_ = unix.Close(current)
				return openErr
			}
			if mkdirErr := unix.Mkdirat(current, part, perm); mkdirErr != nil && !errors.Is(mkdirErr, unix.EEXIST) {
				_ = unix.Close(current)
				return mkdirErr
			}
			next, openErr = unix.Openat(current, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
			if openErr != nil {
				_ = unix.Close(current)
				return openErr
			}
		}
		_ = unix.Close(current)
		current = next
	}
	return unix.Close(current)
}

func mkdirNoFollowDirExclusive(root, relative string, perm uint32) error {
	parts, err := safeRelativeParts(relative)
	if err != nil {
		return err
	}
	if len(parts) == 0 {
		return errors.New("path must contain an entry")
	}
	parentRel := filepath.Join(parts[:len(parts)-1]...)
	if parentRel != "" {
		if err := mkdirNoFollowDir(root, parentRel, perm); err != nil {
			return err
		}
	}
	parent, err := openNoFollowDir(root, parentRel)
	if err != nil {
		return err
	}
	defer parent.Close()
	return unix.Mkdirat(int(parent.Fd()), parts[len(parts)-1], perm)
}

func removeNoFollowPath(root, relative string) error {
	parts, err := safeRelativeParts(relative)
	if err != nil {
		return err
	}
	if len(parts) == 0 {
		return errors.New("cannot remove the root directory")
	}
	parentRel := filepath.Join(parts[:len(parts)-1]...)
	parent, err := openNoFollowDir(root, parentRel)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return err
	}
	defer parent.Close()
	return removeAt(int(parent.Fd()), parts[len(parts)-1])
}

func removeNoFollowTree(root, relative string) error {
	parts, err := safeRelativeParts(relative)
	if err != nil {
		return err
	}
	if len(parts) == 0 {
		return errors.New("cannot remove the root directory")
	}
	parentRel := filepath.Join(parts[:len(parts)-1]...)
	parent, err := openNoFollowDir(root, parentRel)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return err
	}
	defer parent.Close()
	return removeAt(int(parent.Fd()), parts[len(parts)-1])
}

func removeAt(parentFD int, name string) error {
	var stat unix.Stat_t
	if err := unix.Fstatat(parentFD, name, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return err
	}
	if stat.Mode&unix.S_IFMT == unix.S_IFDIR {
		childFD, err := unix.Openat(parentFD, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return err
		}
		child := os.NewFile(uintptr(childFD), name)
		entries, readErr := child.ReadDir(-1)
		if readErr == nil {
			for _, entry := range entries {
				if err := removeAt(childFD, entry.Name()); err != nil {
					readErr = err
					break
				}
			}
		}
		closeErr := child.Close()
		if readErr != nil {
			return readErr
		}
		if closeErr != nil {
			return closeErr
		}
		return unix.Unlinkat(parentFD, name, unix.AT_REMOVEDIR)
	}
	return unix.Unlinkat(parentFD, name, 0)
}

func safeRelativeParts(relative string) ([]string, error) {
	if relative == "" || filepath.IsAbs(relative) {
		return nil, errors.New("path must be relative")
	}
	parts := strings.Split(filepath.ToSlash(relative), "/")
	result := make([]string, 0, len(parts))
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		if part == ".." || strings.ContainsRune(part, 0) {
			return nil, errors.New("path escapes root")
		}
		result = append(result, part)
	}
	if len(result) == 0 {
		return nil, errors.New("path must contain an entry")
	}
	return result, nil
}
