package view

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/wqfc09/unimi/unimifs"
)

// Relay 仅向宿主已授权的新路径交付固定 Git 提交及其可达历史。
// 宿主负责排除原件与私有库。发布前在同卷私有临时目录做离线克隆验证。
func Relay(ctx context.Context, frozen, dest string, s Spec, v Version) error {
	if s.Kind != "git" || v.Commit == "" {
		return errors.New("仅支持固定 Git 版本中转")
	}
	if !filepath.IsAbs(dest) || filepath.Ext(dest) != ".bundle" {
		return errors.New("请指定新 .bundle 文件的绝对路径")
	}
	if err := Verify(ctx, frozen, s, v); err != nil {
		return err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(dest))
	if err != nil {
		return err
	}
	source, err := filepath.EvalSymlinks(frozen)
	if err != nil {
		return err
	}
	source, err = filepath.Abs(source)
	if err != nil {
		return err
	}
	if under(filepath.ToSlash(parent), filepath.ToSlash(source)) {
		return errors.New("中转文件不能写进版本目录")
	}
	tmp, err := os.MkdirTemp(parent, ".relay-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	bundle := filepath.Join(tmp, "project.bundle")
	branch, err := git(ctx, frozen, "symbolic-ref", "HEAD")
	if err != nil {
		return err
	}
	if _, err = git(ctx, frozen, "bundle", "create", bundle, "HEAD", branch); err != nil {
		return err
	}
	info, err := os.Lstat(bundle)
	if err != nil {
		return err
	}
	if err = unimifs.CheckSource(info); err != nil {
		return err
	}
	if err = os.Chmod(bundle, 0600); err != nil {
		return err
	}
	clone := filepath.Join(tmp, "verify")
	if _, err = git(ctx, tmp, "clone", "--template=", "--", bundle, clone); err != nil {
		return err
	}
	if _, err = git(ctx, clone, "fsck", "--full"); err != nil {
		return err
	}
	if err = Verify(ctx, clone, s, v); err != nil {
		return err
	}
	return os.Link(bundle, filepath.Join(parent, filepath.Base(dest)))
}
