package view

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/wqfc09/unimi/unimifs"
)

// 只支持可信的本地普通仓库。禁用系统配置和钩子，不继承宿主 GIT_DIR、索引或凭据。
func git(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.hooksPath=" + os.DevNull, "-c", "core.fsmonitor=false", "-c", "gc.auto=0", "-c", "user.name=UnimiFS", "-c", "user.email=local@unimifs.invalid"}, args...)...)
	cmd.Dir = dir
	for _, v := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(v), "GIT_") {
			cmd.Env = append(cmd.Env, v)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_ALLOW_PROTOCOL=file", "GIT_NO_LAZY_FETCH=1", "GIT_NO_REPLACE_OBJECTS=1", "GIT_OPTIONAL_LOCKS=0", "LC_ALL=C")
	out, err := cmd.Output()
	if err != nil {
		var e *exec.ExitError
		if errors.As(err, &e) {
			return "", fmt.Errorf("git %s: %w %s", args[0], err, strings.TrimSpace(string(e.Stderr)))
		}
		return "", err
	}
	return strings.TrimSuffix(string(out), "\n"), nil
}

func head(ctx context.Context, src string) (string, error) {
	meta := filepath.Join(src, ".git")
	for _, name := range []string{meta, filepath.Join(meta, "objects")} {
		info, err := os.Lstat(name)
		if err != nil || !info.IsDir() {
			return "", fmt.Errorf("需要本地独立 Git 仓库 %q", name)
		}
	}
	for _, name := range []string{"objects/info/alternates", "shallow", "commondir"} {
		if _, err := os.Lstat(filepath.Join(meta, name)); !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("不支持外部或不完整 Git 对象库 %q", name)
		}
	}
	return git(ctx, src, "rev-parse", "--verify", "HEAD^{commit}")
}

func checkHistory(ctx context.Context, src, id string, s Spec) error {
	// 被大小过滤器排除的对象有 ~ 前缀。完整历史也随副本交付。
	omitted, err := git(ctx, src, "rev-list", "--objects", "--filter=blob:limit="+fmt.Sprint(unimifs.MaxFileBytes+1), "--filter-print-omitted", "--no-object-names", id)
	if err != nil {
		return err
	}
	if strings.Contains(omitted, "~") {
		return errors.New("Git 历史含超过 64 MiB 的文件")
	}
	tree, err := git(ctx, src, "ls-tree", "-rz", id)
	if err != nil {
		return err
	}
	for row := range strings.SplitSeq(tree, "\x00") {
		if row == "" {
			continue
		}
		meta, p, ok := strings.Cut(row, "\t")
		if !ok || (!strings.HasPrefix(meta, "100644 blob ") && !strings.HasPrefix(meta, "100755 blob ")) || unimifs.CheckPath(p) != nil {
			return fmt.Errorf("Git 不支持的文件 %q", p)
		}
		for _, d := range s.Data {
			if under(p, d) || under(d, p) {
				return fmt.Errorf("Git 路径 %q 与数据目录 %q 冲突", p, d)
			}
		}
	}
	return nil
}

// 从空仓库拉取本地 HEAD，既不复制配置和钩子，也不留下远端地址和共享对象。
func initGit(ctx context.Context, src, dest, branch, id string, s Spec) error {
	if len(s.Data) > 0 {
		args := []string{"--literal-pathspecs", "ls-files", "-z", "--"}
		if paths, err := git(ctx, src, append(args, s.Data...)...); err != nil {
			return err
		} else if paths != "" {
			return errors.New("数据目录已进入 Git 索引")
		}
	}
	if _, err := git(ctx, dest, "check-ref-format", "refs/heads/"+branch); err != nil {
		return err
	}
	if _, err := git(ctx, dest, "init", "--template=", "-b", branch); err != nil {
		return err
	}
	if _, err := git(ctx, dest, "-c", "core.logAllRefUpdates=false", "fetch", "--no-tags", "--no-write-fetch-head", "--update-head-ok", "--no-recurse-submodules", "--", src, id+":refs/heads/"+branch); err != nil {
		return err
	}
	got, err := head(ctx, dest)
	if err != nil {
		return err
	}
	if got != id {
		return errors.New("复制期间 HEAD 已变化")
	}
	if _, err := git(ctx, dest, "read-tree", "HEAD"); err != nil {
		return err
	}
	if len(s.Data) > 0 {
		var exclude strings.Builder
		for _, p := range s.Data {
			fmt.Fprintf(&exclude, "/%s/\n", p)
		}
		info := filepath.Join(dest, ".git", "info")
		if err := os.MkdirAll(info, 0700); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(info, "exclude"), []byte(exclude.String()), 0600)
	}
	return nil
}

func commitTree(ctx context.Context, dest string) (string, error) {
	if _, err := git(ctx, dest, "add", "-A", "--", "."); err != nil {
		return "", err
	}
	staged, err := git(ctx, dest, "write-tree")
	if err != nil {
		return "", err
	}
	prev, err := git(ctx, dest, "rev-parse", "HEAD^{tree}")
	if err != nil {
		return "", err
	}
	if staged != prev {
		if _, err := git(ctx, dest, "commit", "--no-gpg-sign", "-m", "UnimiFS checkpoint"); err != nil {
			return "", err
		}
	}
	return head(ctx, dest)
}
