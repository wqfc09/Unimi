package sandbox

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/wqfc09/unimi/core/contract/errs"
	role "github.com/wqfc09/unimi/core/contract/roles/sandbox"
)

// configureLinuxCgroupLimits 仅配置本次新建的空子 cgroup，不修改父级控制器。
func configureLinuxCgroupLimits(path string, limits role.Limits) error {
	for _, limit := range []struct {
		name  string
		value int64
	}{
		{"memory.max", limits.MemoryBytes},
		{"pids.max", int64(limits.Processes)},
	} {
		if limit.value == 0 {
			continue
		}
		filePath := filepath.Join(path, limit.name)
		// 不加 O_CREATE：对应 controller 没有委派时明确失败，不能伪造控制文件。
		file, err := os.OpenFile(filePath, os.O_WRONLY|os.O_TRUNC, 0)
		if err != nil {
			return errs.Wrap(err, errs.Precondition, "cgroup_limit_unavailable", fmt.Sprintf("专属 cgroup 的 %s 未获委派或不可写", limit.name))
		}
		_, writeErr := file.WriteString(strconv.FormatInt(limit.value, 10))
		closeErr := file.Close()
		if writeErr != nil {
			return errs.Wrap(writeErr, errs.Precondition, "cgroup_limit_write_failed", fmt.Sprintf("无法设置专属 cgroup 的 %s", limit.name))
		}
		if closeErr != nil {
			return errs.Wrap(closeErr, errs.Precondition, "cgroup_limit_write_failed", fmt.Sprintf("无法确认专属 cgroup 的 %s 写入", limit.name))
		}
		data, err := os.ReadFile(filePath)
		if err != nil {
			return errs.Wrap(err, errs.Precondition, "cgroup_limit_readback_failed", fmt.Sprintf("无法重读专属 cgroup 的 %s", limit.name))
		}
		observed, parseErr := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
		matches := parseErr == nil && observed == limit.value
		if limit.name == "memory.max" && parseErr == nil {
			// 内核按页向上取整；结果最多比请求多一页以内。
			pageSize := int64(os.Getpagesize())
			matches = observed >= limit.value && observed-limit.value < pageSize && observed%pageSize == 0
		}
		if !matches {
			return errs.New(errs.Precondition, "cgroup_limit_readback_mismatch", fmt.Sprintf("专属 cgroup 的 %s 重读结果与请求不一致", limit.name))
		}
	}
	return nil
}
