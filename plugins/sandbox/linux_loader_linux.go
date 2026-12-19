package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"

	role "github.com/wqfc09/unimi/core/contract/roles/sandbox"
)

// Linux 的 ELF 解释器使用编译时路径；路径归一化不能丢失已授权库的标准别名。
// 这里只建立指向现有可见只读目标的链接，不挂入任何额外宿主文件。
func linuxLoaderAliases(view role.View) ([]string, error) {
	aliases := []string{"/lib64/ld-linux-x86-64.so.2", "/lib/x86_64-linux-gnu"}
	if runtime.GOARCH == "arm64" {
		aliases = []string{"/lib/ld-linux-aarch64.so.1", "/lib/aarch64-linux-gnu"}
	}
	aliases = append(aliases, "/bin", "/sbin")
	var args []string
	for _, alias := range aliases {
		target, err := filepath.EvalSymlinks(alias)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		visible, alreadyVisible := false, false
		for _, path := range view.ReadOnly {
			visible = visible || contains(path, target)
			alreadyVisible = alreadyVisible || contains(path, alias)
		}
		for _, path := range view.ReadWrite {
			alreadyVisible = alreadyVisible || contains(path, alias)
		}
		for _, hidden := range view.Hidden {
			if contains(hidden, target) || contains(hidden, alias) {
				visible = false
			}
		}
		if visible && !alreadyVisible && target != alias {
			args = append(args, "--dir", filepath.Dir(alias), "--symlink", target, alias)
		}
	}
	return args, nil
}
