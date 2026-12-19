// Package sandbox 提供原生沙箱规则规划；尚未开放 Agent 生命周期执行。
package sandbox

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode"

	"github.com/wqfc09/unimi/core/contract/errs"
	role "github.com/wqfc09/unimi/core/contract/roles/sandbox"
)

// SeatbeltProfile 生成默认拒绝的规则；调用方必须另外建立可靠的生命周期监督。
// 规则只开放显式视图，子进程继承限制，不导入系统的宽泛兼容配置。
func SeatbeltProfile(spec role.Spec) (string, error) {
	view, err := validate(spec)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	out.WriteString("(version 1)\n(deny default)\n(allow process-exec process-fork)\n(allow sysctl-read)\n")
	// dyld ignition 需要打开根目录句柄；literal 不授予子路径读取权限。
	out.WriteString("(allow file-read-data (literal \"/\"))\n")
	for _, path := range view.ReadOnly {
		fmt.Fprintf(&out, "(allow file-read* (subpath %s))\n", seatbeltQuote(path))
	}
	for _, path := range view.ReadWrite {
		fmt.Fprintf(&out, "(allow file-read* file-write* (subpath %s))\n", seatbeltQuote(path))
	}
	for _, path := range view.Hidden {
		fmt.Fprintf(&out, "(deny file-read* file-write* (subpath %s))\n", seatbeltQuote(path))
	}
	if spec.Network.Policy == "open" {
		out.WriteString("(allow network*)\n")
	}
	return out.String(), nil
}

// BubblewrapPlan 是待补齐安全层的命令规划，不能直接当作已验收后端。
type BubblewrapPlan struct {
	Args          []string `json:"args"`
	Preconditions []string `json:"preconditions"`
}

// PlanBubblewrap 规划空根文件系统上的显式挂载，不执行进程或修改宿主。
// 此函数不安装 cgroup、Landlock 或 seccomp，调用方不得用纯规划开放 Agent 执行。
func PlanBubblewrap(spec role.Spec) (BubblewrapPlan, error) {
	view, err := validate(spec)
	if err != nil {
		return BubblewrapPlan{}, err
	}
	return planBubblewrap(spec, view)
}

// planBubblewrap 仅规划已校验的文件与网络视图；监督器另外兑现专属 cgroup 限制。
func planBubblewrap(spec role.Spec, view role.View) (BubblewrapPlan, error) {
	for _, layer := range [][]string{view.ReadOnly, view.ReadWrite, view.Hidden} {
		for _, path := range layer {
			if contains(linuxScratchRoot, path) || contains(path, linuxScratchRoot) {
				return BubblewrapPlan{}, errs.New(errs.InvalidInput, "private_scratch_conflict", "显式视图不能覆盖或隐藏沙箱私有临时目录")
			}
			if contains("/proc", path) || contains(path, "/proc") {
				return BubblewrapPlan{}, errs.New(errs.InvalidInput, "private_proc_conflict", "显式视图不能覆盖或隐藏沙箱私有进程目录")
			}
			if contains("/dev", path) || contains(path, "/dev") {
				return BubblewrapPlan{}, errs.New(errs.InvalidInput, "private_devices_conflict", "显式视图不能覆盖或隐藏沙箱私有设备目录")
			}
		}
	}
	// 私有设备层和进程层的边界拒绝显式视图交叠，后续挂载不能替换它们。
	args := []string{"--unshare-user", "--unshare-pid", "--unshare-ipc", "--unshare-uts", "--new-session", "--cap-drop", "ALL", "--clearenv", "--dev", "/dev", "--proc", "/proc", "--tmpfs", linuxScratchRoot}
	if spec.Network.Policy != "open" {
		args = append(args, "--unshare-net")
	}
	// 视图层不允许交叠，只需按路径稳定排序；隐藏层最后覆盖。
	for _, path := range view.ReadOnly {
		args = append(args, "--ro-bind", path, path)
	}
	for _, path := range view.ReadWrite {
		args = append(args, "--bind", path, path)
	}
	for _, path := range view.Hidden {
		// 未被挂载的路径本已不可见，无需制造额外的挂载点。
		visible := false
		for _, parent := range append(append([]string{}, view.ReadOnly...), view.ReadWrite...) {
			visible = visible || contains(parent, path)
		}
		if !visible {
			continue
		}
		info, err := os.Stat(path)
		if err != nil {
			return BubblewrapPlan{}, errs.Wrap(err, errs.InvalidInput, "view_path_unavailable", "隐藏路径无法检查")
		}
		if info.IsDir() {
			args = append(args, "--tmpfs", path, "--remount-ro", path)
		} else {
			args = append(args, "--ro-bind", "/dev/null", path)
		}
	}
	args = append(args, "--chdir", view.Workdir)
	return BubblewrapPlan{Args: args, Preconditions: []string{
		"bubblewrap 与用户命名空间必须在目标 Linux 实测",
		"独立监督启动器须在命名空间内安装并确认 Landlock 与 seccomp；本规划自身不执行限制",
		"启动器须接入并确认独立守护、PID 命名空间 init 与 cgroup v2 整树监督",
	}}, nil
}

func validate(spec role.Spec) (role.View, error) {
	if spec.Limits.MemoryBytes < 0 || spec.Limits.Processes < 0 || spec.Limits.CPUSeconds < 0 {
		return role.View{}, errs.New(errs.InvalidInput, "invalid_limits", "资源限制不能为负数")
	}
	if spec.Limits != (role.Limits{}) {
		return role.View{}, errs.New(errs.Precondition, "resource_limits_unavailable", "当前规则组件不能兑现资源限制")
	}
	return validateViewAndNetwork(spec)
}

// validateViewAndNetwork 由平台启动器在确认限额可兑现后复用。
func validateViewAndNetwork(spec role.Spec) (role.View, error) {
	switch spec.Network.Policy {
	case "none", "open":
		if spec.Network.Proxy != "" || len(spec.Network.Allow) != 0 {
			return role.View{}, errs.New(errs.InvalidInput, "unused_network_rules", "none/open 策略不接受代理或例外清单")
		}
	case "public_no_lan", "unimi_only":
		return role.View{}, errs.New(errs.Precondition, "egress_enforcement_unavailable", "尚未接入可兑现代理专用连接的规则，拒绝生成放行规则")
	default:
		return role.View{}, errs.New(errs.InvalidInput, "invalid_network_policy", "必须明确指定网络策略")
	}
	return validateView(spec.View)
}

func validateView(input role.View) (role.View, error) {
	view := role.View{}
	for _, layer := range []struct {
		src []string
		dst *[]string
	}{
		{input.ReadOnly, &view.ReadOnly}, {input.ReadWrite, &view.ReadWrite}, {input.Hidden, &view.Hidden},
	} {
		for _, path := range layer.src {
			canonical, err := canonicalPath(path)
			if err != nil {
				return role.View{}, err
			}
			*layer.dst = append(*layer.dst, canonical)
		}
		sort.Strings(*layer.dst)
	}
	for _, ro := range view.ReadOnly {
		for _, rw := range view.ReadWrite {
			if contains(ro, rw) || contains(rw, ro) {
				return role.View{}, errs.New(errs.InvalidInput, "overlapping_view_permissions", "只读与可写视图不能交叠")
			}
		}
	}
	for _, hidden := range view.Hidden {
		for _, ro := range view.ReadOnly {
			if contains(hidden, ro) {
				return role.View{}, errs.New(errs.InvalidInput, "hidden_visible_overlap", "显式只读层不能位于隐藏路径内")
			}
		}
		for _, rw := range view.ReadWrite {
			if contains(rw, hidden) || contains(hidden, rw) {
				return role.View{}, errs.New(errs.InvalidInput, "hidden_writable_overlap", "隐藏路径不能与可写视图交叠，否则重命名可能改变路径限制")
			}
		}
	}
	var err error
	view.Workdir, err = canonicalPath(input.Workdir)
	if err != nil {
		return role.View{}, err
	}
	info, err := os.Stat(view.Workdir)
	if err != nil || !info.IsDir() {
		return role.View{}, errs.New(errs.InvalidInput, "invalid_workdir", "工作目录必须是已有目录")
	}
	visible := false
	for _, path := range append(append([]string{}, view.ReadOnly...), view.ReadWrite...) {
		visible = visible || contains(path, view.Workdir)
	}
	for _, hidden := range view.Hidden {
		if contains(hidden, view.Workdir) {
			visible = false
			break
		}
	}
	if !visible {
		return role.View{}, errs.New(errs.InvalidInput, "workdir_not_visible", "工作目录必须位于可见视图内")
	}
	return view, nil
}

func canonicalPath(path string) (string, error) {
	if !filepath.IsAbs(path) || strings.ContainsFunc(path, unicode.IsControl) {
		return "", errs.New(errs.InvalidInput, "invalid_view_path", "视图路径必须是无控制字符的绝对路径")
	}
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", errs.Wrap(err, errs.InvalidInput, "view_path_unavailable", "视图路径必须已存在并可解析")
	}
	if strings.ContainsFunc(canonical, unicode.IsControl) {
		return "", errs.New(errs.InvalidInput, "invalid_view_path", "解析后的路径不能包含控制字符")
	}
	if canonical == string(filepath.Separator) {
		return "", errs.New(errs.InvalidInput, "root_view_forbidden", "视图不能暴露整个宿主根目录")
	}
	return canonical, nil
}

func contains(parent, child string) bool {
	return parent == child || strings.HasPrefix(child, parent+string(filepath.Separator))
}

func seatbeltQuote(path string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(path) + `"`
}
