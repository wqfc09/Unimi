//go:build !linux

package sandbox

import "github.com/wqfc09/unimi/core/contract/errs"

func probeConfiguredLinux(LinuxSupervisorConfig) error {
	return errs.New(errs.Unavailable, "linux_only", "显式 Linux 后端仅能在 Linux 使用")
}
