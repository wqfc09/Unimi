package snapshot

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// ContentRevision 标识普通目录树的路径、文件字节和符号链接目标。
// 权限、所有者和时间可在恢复时归一化，不属于此版本标识。
func ContentRevision(ctx context.Context, root string) (string, error) {
	root = filepath.Clean(root)
	tree := sha256.New()
	_, _ = io.WriteString(tree, "unimi.snapshot.content.v1\x00")
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if path == root {
			if !entry.IsDir() {
				return fmt.Errorf("snapshot root must be a directory")
			}
			return nil
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		_, _ = io.WriteString(tree, filepath.ToSlash(relative)+"\x00")
		switch {
		case entry.IsDir():
			_, _ = io.WriteString(tree, "dir\x00")
		case entry.Type()&os.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			_, _ = io.WriteString(tree, "link\x00"+target+"\x00")
		case entry.Type().IsRegular():
			file, err := os.Open(path)
			if err != nil {
				return err
			}
			content := sha256.New()
			_, copyErr := io.Copy(content, file)
			closeErr := file.Close()
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
			// 固定长度摘要隔开文件内容和下一个路径。
			_, _ = io.WriteString(tree, "file\x00")
			_, _ = tree.Write(content.Sum(nil))
		default:
			return fmt.Errorf("unsupported snapshot entry %q", relative)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(tree.Sum(nil)), nil
}
