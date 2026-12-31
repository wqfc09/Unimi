package view

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
)

func Freeze(ctx context.Context, src, dest string, s Spec) (Version, error) {
	v, _, err := build(ctx, src, dest, s, "baseline", nil, true)
	return v, err
}

func Checkout(ctx context.Context, frozen, dest, branch string, s Spec, v Version) (string, error) {
	_, method, err := build(ctx, frozen, dest, s, branch, &v, false)
	return method, err
}

func Seal(ctx context.Context, work, dest string, s Spec) (Version, error) {
	v, _, err := build(ctx, work, dest, s, "checkpoint", nil, false)
	return v, err
}

func Verify(ctx context.Context, frozen string, s Spec, v Version) error {
	if err := s.validate(); err != nil {
		return err
	}
	m, err := Manifest(ctx, frozen)
	if err != nil {
		return err
	}
	return verify(ctx, frozen, s, v, m)
}

func verify(ctx context.Context, root string, s Spec, v Version, m map[string]string) error {
	if digest(m) != v.Digest {
		return errors.New("版本内容不匹配")
	}
	if s.Kind == "plain" {
		if v.Commit != "" {
			return errors.New("普通版本不应有提交")
		}
		return nil
	}
	id, err := head(ctx, root)
	if err != nil {
		return err
	}
	if id != v.Commit {
		return errors.New("Git 提交不匹配")
	}
	if err := checkHistory(ctx, root, id, s); err != nil {
		return err
	}
	for _, dir := range s.Data {
		if m[dir] != "dir" {
			return fmt.Errorf("缺少数据目录 %q", dir)
		}
	}
	return nil
}

// 私有目标的父目录由调用者持有，不能位于工作树中。失败只清理由本次创建的目录。
func build(ctx context.Context, src, dest string, s Spec, branch string, want *Version, initial bool) (v Version, method string, err error) {
	if err = s.validate(); err != nil {
		return
	}
	src, dest, err = prepare(src, dest)
	if err != nil {
		return
	}
	defer func() {
		if err != nil {
			v = Version{}
			method = ""
			err = errors.Join(err, os.RemoveAll(dest))
		}
	}()

	var before map[string]string
	onlyGit := initial && s.Kind == "git"
	var prefixes []string
	if initial {
		prefixes = s.Data
	}
	if !onlyGit {
		before, err = scan(ctx, src, prefixes)
		if err != nil {
			return
		}
		if want != nil {
			if err = verify(ctx, src, s, *want, before); err != nil {
				return
			}
		}
	}
	if s.Kind != "plain" {
		id, e := head(ctx, src)
		if e != nil {
			return v, "", e
		}
		if want != nil {
			if id != want.Commit {
				return v, "", errors.New("Git 提交已变化")
			}
		} else {
			if err = checkHistory(ctx, src, id, s); err != nil {
				return
			}
			if !initial {
				branch, err = git(ctx, src, "symbolic-ref", "--short", "HEAD")
				if err != nil {
					return
				}
			}
		}
		if err = initGit(ctx, src, dest, branch, id, s); err != nil {
			return
		}
		v.Commit = id
		if initial {
			if _, err = git(ctx, dest, "checkout-index", "--all"); err != nil {
				return
			}
		}
	}
	if !onlyGit {
		method, err = copyTree(ctx, src, dest, before)
		if err != nil {
			return
		}
		if err = compare(ctx, src, prefixes, before); err != nil {
			return
		}
		if len(prefixes) > 0 {
			if err = compare(ctx, dest, prefixes, before); err != nil {
				return
			}
		}
	}
	if s.Kind != "plain" {
		if !initial && want == nil {
			v.Commit, err = commitTree(ctx, dest)
			if err != nil {
				return
			}
		}
		if s.Kind == "git" {
			method = "git"
		} else {
			method = "git+" + method
		}
	}
	after, err := Manifest(ctx, dest)
	if err != nil {
		return
	}
	if s.Kind != "plain" {
		if err = checkFiles(ctx, dest, s, after); err != nil {
			return
		}
	}
	if (!initial || s.Kind == "plain") && !maps.Equal(before, after) {
		return v, "", errors.New("副本内容不匹配")
	}
	v.Digest = digest(after)
	if want != nil && v != *want {
		return v, "", errors.New("派生目录与指定版本不匹配")
	}
	return
}

func compare(ctx context.Context, root string, prefixes []string, before map[string]string) error {
	after, err := scan(ctx, root, prefixes)
	if err != nil {
		return err
	}
	if !maps.Equal(before, after) {
		return errors.New("复制期间目录内容发生变化")
	}
	return nil
}

func checkFiles(ctx context.Context, root string, s Spec, m map[string]string) error {
	for _, dir := range s.Data {
		if m[dir] != "dir" {
			return fmt.Errorf("缺少数据目录 %q", dir)
		}
	}
	tracked, err := git(ctx, root, "ls-files", "-z")
	if err != nil {
		return err
	}
	files := map[string]bool{}
	for p := range strings.SplitSeq(tracked, "\x00") {
		if p != "" {
			files[p] = true
		}
	}
	for p, mode := range m {
		if mode == "dir" {
			continue
		}
		data := false
		for _, dir := range s.Data {
			if under(p, dir) {
				data = true
				break
			}
		}
		if files[p] == data {
			return fmt.Errorf("文件 %q 被 Git 忽略或与数据区冲突", p)
		}
	}
	return nil
}

func prepare(src, dest string) (string, string, error) {
	if src == "" || dest == "" {
		return "", "", errors.New("需要源和目标路径")
	}
	info, err := os.Lstat(src)
	if err != nil {
		return "", "", err
	}
	if !info.IsDir() {
		return "", "", errors.New("源必须是实际目录")
	}
	src, err = filepath.Abs(src)
	if err != nil {
		return "", "", err
	}
	src, err = filepath.EvalSymlinks(src)
	if err != nil {
		return "", "", err
	}
	dest, err = filepath.Abs(dest)
	if err != nil {
		return "", "", err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(dest))
	if err != nil {
		return "", "", err
	}
	dest = filepath.Join(parent, filepath.Base(dest))
	if under(filepath.ToSlash(dest), filepath.ToSlash(src)) || src == string(filepath.Separator) {
		return "", "", errors.New("目标不能位于源内")
	}
	if err = os.Mkdir(dest, 0700); err != nil {
		return "", "", err
	}
	return src, dest, nil
}
