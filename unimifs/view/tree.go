// Package view 在宿主私有存储里固定版本并派生独立普通目录。调用者负责授权和停止写入。
package view

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/wqfc09/unimi/unimifs"
)

type Spec struct {
	Kind string
	Data []string
}

type Version struct {
	Commit string
	Digest string
}

func (s Spec) validate() error {
	switch s.Kind {
	case "plain", "git":
		if len(s.Data) != 0 {
			return errors.New("只有 hybrid 可指定数据目录")
		}
	case "hybrid":
		if len(s.Data) == 0 {
			return errors.New("hybrid 缺少数据目录")
		}
	default:
		return errors.New("未知工作区类型")
	}
	for i, p := range s.Data {
		if unimifs.CheckPath(p) != nil || strings.ContainsAny(p, "*?[]\r\n") || strings.Contains("/"+strings.ToLower(p)+"/", "/.git/") {
			return fmt.Errorf("无效数据目录 %q", p)
		}
		for _, q := range s.Data[:i] {
			if under(p, q) || under(q, p) {
				return fmt.Errorf("数据目录重叠 %q 和 %q", p, q)
			}
		}
	}
	return nil
}

func under(p, dir string) bool {
	return strings.HasPrefix(strings.ToLower(p)+"/", strings.TrimSuffix(strings.ToLower(dir), "/")+"/")
}

func Manifest(ctx context.Context, root string) (map[string]string, error) {
	return scan(ctx, root, nil)
}

// 读取用户原仓库时只遍历声明的数据前缀，不检查或复制其他未提交内容。
func scan(ctx context.Context, root string, prefixes []string) (map[string]string, error) {
	info, err := os.Lstat(root)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errors.New("工作区根必须是实际目录")
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	m := map[string]string{}
	err = fs.WalkDir(r.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if p == "." {
			return nil
		}
		if p == ".git" && d.IsDir() {
			return fs.SkipDir
		}
		if len(prefixes) > 0 {
			keep := false
			for _, prefix := range prefixes {
				if under(p, prefix) || under(prefix, p) {
					keep = true
					break
				}
			}
			if !keep {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
		}
		if strings.EqualFold(d.Name(), ".git") || unimifs.CheckPath(p) != nil {
			return fmt.Errorf("不支持路径 %q", p)
		}
		if d.IsDir() {
			m[p] = "dir"
			return nil
		}
		f, info, err := unimifs.OpenSource(r, p)
		if err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
		defer f.Close()
		h := sha256.New()
		n, err := io.Copy(h, io.LimitReader(f, info.Size()+1))
		if err != nil {
			return err
		}
		if n != info.Size() {
			return fmt.Errorf("读取期间文件大小变化 %q", p)
		}
		mode := "100644"
		if info.Mode()&0111 != 0 {
			mode = "100755"
		}
		m[p] = fmt.Sprintf("%s:%x", mode, h.Sum(nil))
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, dir := range prefixes {
		if m[dir] != "dir" {
			return nil, fmt.Errorf("缺少数据目录 %q", dir)
		}
	}
	return m, nil
}

func digest(m map[string]string) string {
	h := sha256.New()
	for _, k := range slices.Sorted(maps.Keys(m)) {
		fmt.Fprintf(h, "%s\x00%s\x00", k, m[k])
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

func copyTree(ctx context.Context, src, dest string, m map[string]string) (string, error) {
	root, err := os.OpenRoot(src)
	if err != nil {
		return "", err
	}
	defer root.Close()
	method := ""
	for _, p := range slices.Sorted(maps.Keys(m)) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		out := filepath.Join(dest, filepath.FromSlash(p))
		if m[p] == "dir" {
			if err := os.MkdirAll(out, 0700); err != nil {
				return "", err
			}
			continue
		}
		f, info, err := unimifs.OpenSource(root, p)
		if err != nil {
			return "", err
		}
		how := clone(f, out)
		if how == "" {
			how = "copy"
			var dst *os.File
			dst, err = os.OpenFile(out, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if err == nil {
				_, err = io.Copy(dst, io.LimitReader(f, info.Size()))
				err = errors.Join(err, dst.Close())
			}
		}
		if err = errors.Join(err, f.Close()); err != nil {
			return "", err
		}
		if method != "copy" {
			method = how
		}
		if err := os.Chmod(out, 0600|info.Mode()&0111); err != nil {
			return "", err
		}
	}
	if method == "" {
		method = "copy"
	}
	return method, nil
}
