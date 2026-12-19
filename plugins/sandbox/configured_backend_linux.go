package sandbox

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"unsafe"

	"github.com/wqfc09/unimi/core/contract/errs"
	"golang.org/x/sys/unix"
)

func probeConfiguredLinux(cfg LinuxSupervisorConfig) error {
	for _, entry := range []struct {
		path       string
		executable bool
	}{
		{cfg.HelperPath, true}, {cfg.BubblewrapPath, true},
		{cfg.CgroupParent, false}, {cfg.RuntimeParent, false},
	} {
		path, err := canonicalPath(entry.path)
		if err != nil {
			return errs.Wrap(err, errs.Unavailable, "linux_backend_path_unavailable", "需要显式、已存在的 Linux 沙箱绝对路径")
		}
		info, err := os.Stat(path)
		if err != nil {
			return errs.Wrap(err, errs.Unavailable, "linux_backend_path_unavailable", path)
		}
		mode := uint32(unix.W_OK | unix.X_OK)
		if entry.executable {
			if !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
				return errs.New(errs.Unavailable, "linux_backend_executable_unavailable", path+" 必须是可执行普通文件")
			}
			mode = unix.R_OK | unix.X_OK
		} else if !info.IsDir() {
			return errs.New(errs.Unavailable, "linux_backend_parent_unavailable", path+" 必须是现有目录")
		}
		if err := unix.Access(path, mode); err != nil {
			return errs.Wrap(err, errs.Unavailable, "linux_backend_path_access_denied", path)
		}
	}
	var stat unix.Statfs_t
	if err := unix.Statfs(cfg.CgroupParent, &stat); err != nil {
		return errs.Wrap(err, errs.Unavailable, "cgroup_parent_unavailable", "无法观察 cgroup 父级")
	}
	if stat.Type != unix.CGROUP2_SUPER_MAGIC {
		return errs.New(errs.Unavailable, "cgroup_v2_required", "沙箱父级必须位于真实 cgroup v2 文件系统")
	}
	for _, name := range []string{"cgroup.controllers", "cgroup.subtree_control"} {
		data, err := os.ReadFile(filepath.Join(cfg.CgroupParent, name))
		if err != nil {
			return errs.Wrap(err, errs.Unavailable, "cgroup_memory_unavailable", "无法读取父级 "+name)
		}
		if !slices.Contains(strings.Fields(string(data)), "memory") {
			return errs.New(errs.Unavailable, "cgroup_memory_not_delegated", "父级必须提供并已向子级启用 memory 控制器")
		}
	}
	for _, name := range []string{"cgroup.procs", "cgroup.kill"} {
		if err := unix.Access(filepath.Join(cfg.CgroupParent, name), unix.W_OK); err != nil {
			return errs.Wrap(err, errs.Unavailable, "cgroup_control_not_delegated", "父级缺少可写的 "+name)
		}
	}
	for _, namespace := range []string{"user", "pid", "net", "mnt", "ipc", "uts"} {
		if _, err := os.Stat("/proc/self/ns/" + namespace); err != nil {
			return errs.Wrap(err, errs.Unavailable, "linux_namespace_unavailable", namespace)
		}
		data, err := os.ReadFile("/proc/sys/user/max_" + namespace + "_namespaces")
		if err != nil {
			return errs.Wrap(err, errs.Unavailable, "linux_namespace_limit_unavailable", namespace)
		}
		limit, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
		if err != nil || limit == 0 {
			return errs.New(errs.Unavailable, "linux_namespace_disabled", namespace+" 命名空间数量上限无效或为零")
		}
	}
	if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		return errs.New(errs.Unavailable, "linux_architecture_unsupported", "seccomp 只支持 Linux amd64/arm64")
	}
	abi, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, unix.LANDLOCK_CREATE_RULESET_VERSION)
	if errno != 0 || abi < 3 {
		return errs.New(errs.Unavailable, "landlock_abi_unavailable", fmt.Sprintf("需要 Landlock ABI >= 3，观察到 ABI %d，errno %v", abi, errno))
	}
	for _, action := range []uint32{unix.SECCOMP_RET_KILL_PROCESS, unix.SECCOMP_RET_ERRNO, unix.SECCOMP_RET_ALLOW} {
		_, _, errno := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_GET_ACTION_AVAIL, 0, uintptr(unsafe.Pointer(&action)))
		if errno != 0 {
			return errs.Wrap(errno, errs.Unavailable, "seccomp_action_unavailable", "内核无法确认所需 seccomp 动作")
		}
	}
	fd, err := unix.PidfdOpen(os.Getpid(), 0)
	if err != nil {
		return errs.Wrap(err, errs.Unavailable, "pidfd_unavailable", "无法取得只读自身 pidfd 前提")
	}
	return unix.Close(fd)
}
