package resource

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
)

// GitObservation 是当前只读Git观察；HeadChanged 以登记时的HEAD为基线。
type GitObservation struct {
	Head        string    `json:"head"`
	Dirty       bool      `json:"dirty"`
	HeadChanged bool      `json:"head_changed"`
	ObservedAt  time.Time `json:"observed_at"`
}

func observeWorkspaceGit(ctx context.Context, root string) (GitObservation, error) {
	binary, err := exec.LookPath("git")
	if err != nil {
		return GitObservation{}, errs.New(errs.Unavailable, "git_binary_unavailable", "当前机器没有可用的Git二进制")
	}
	run := func(stdin []byte, args ...string) ([]byte, error) {
		argv := []string{"--no-pager", "--no-optional-locks", "-c", "core.fsmonitor=false", "-c", "core.hooksPath=" + os.DevNull, "-c", "core.untrackedCache=false", "-c", "core.attributesFile=" + os.DevNull, "-c", "gc.auto=0", "-c", "maintenance.auto=false"}
		cmd := exec.CommandContext(ctx, binary, append(argv, args...)...)
		cmd.Dir = root
		cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=/nonexistent", "LANG=C", "LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_SYSTEM=" + os.DevNull, "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_ATTR_NOSYSTEM=1", "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0"}
		cmd.Stdin = bytes.NewReader(stdin)
		cmd.Stderr = io.Discard
		output, err := cmd.Output()
		if err != nil {
			var exited *exec.ExitError
			// 本处唯一config查询以退出1表示没有匹配键；其他失败保持不可用。
			if args[0] == "config" && errors.As(err, &exited) && exited.ExitCode() == 1 {
				return nil, nil
			}
			return nil, errs.New(errs.Unavailable, "git_repository_unavailable", "Git只读命令未成功，未记录原始输出")
		}
		return output, nil
	}
	top, err := run(nil, "rev-parse", "--show-toplevel")
	if err != nil {
		return GitObservation{}, err
	}
	rootInfo, err := os.Stat(root)
	if err != nil {
		return GitObservation{}, errs.New(errs.Unavailable, "git_repository_unavailable", "登记目录当前不可用")
	}
	topInfo, err := os.Stat(strings.TrimSuffix(string(top), "\n"))
	if err != nil || !os.SameFile(rootInfo, topInfo) {
		return GitObservation{}, errs.New(errs.InvalidInput, "git_root_required", "Git或hybrid工作区必须登记Git工作树根目录")
	}
	// status可能执行属性过滤器或递归子模块；当前切片在进入这些路径之前明确拒绝。
	index, err := run(nil, "ls-files", "--stage", "-z")
	if err != nil {
		return GitObservation{}, err
	}
	var paths bytes.Buffer
	for _, entry := range bytes.Split(index, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		if bytes.HasPrefix(entry, []byte("160000 ")) {
			return GitObservation{}, errs.New(errs.Unavailable, "git_submodules_unsupported", "当前只读观察尚未覆盖Git子模块")
		}
		_, name, ok := bytes.Cut(entry, []byte{'\t'})
		if !ok {
			return GitObservation{}, errs.New(errs.Unavailable, "git_index_unreadable", "Git索引结果无法识别")
		}
		paths.Write(name)
		paths.WriteByte(0)
	}
	if paths.Len() > 0 {
		attributes, err := run(paths.Bytes(), "check-attr", "-z", "--stdin", "filter")
		if err != nil {
			return GitObservation{}, err
		}
		fields := bytes.Split(attributes, []byte{0})
		for i := 2; i < len(fields); i += 3 {
			value := string(fields[i])
			if value != "unspecified" && value != "unset" {
				return GitObservation{}, errs.New(errs.Unavailable, "git_external_filter_unsupported", "被跟踪文件使用Git属性过滤器，当前只读观察不会执行它")
			}
		}
		// check-attr的状态词也可能是同名驱动，不能据字面值放行自定义命令。
		drivers, err := run(nil, "config", "--null", "--name-only", "--get-regexp", `^filter\.(unset|unspecified)\.(clean|process)$`)
		if err != nil {
			return GitObservation{}, err
		}
		if len(drivers) > 0 {
			return GitObservation{}, errs.New(errs.Unavailable, "git_external_filter_unsupported", "Git属性状态词与同名外部过滤器存在歧义，当前只读观察不会执行它")
		}
	}
	output, err := run(nil, "status", "--porcelain=v2", "-z", "--branch", "--untracked-files=normal", "--ignore-submodules=all", "--no-renames")
	if err != nil {
		return GitObservation{}, err
	}
	result := GitObservation{ObservedAt: time.Now().UTC()}
	for _, entry := range bytes.Split(output, []byte{0}) {
		if bytes.HasPrefix(entry, []byte("# branch.oid ")) {
			head := strings.TrimPrefix(string(entry), "# branch.oid ")
			if head != "(initial)" && head != "" {
				result.Head = "git:" + head
			}
		} else if len(entry) > 0 && entry[0] != '#' {
			result.Dirty = true
		}
	}
	if result.Head == "" {
		return GitObservation{}, errs.New(errs.Unavailable, "git_head_unavailable", "Git工作区尚无可读取的HEAD提交，不能报告有效版本")
	}
	return result, nil
}
