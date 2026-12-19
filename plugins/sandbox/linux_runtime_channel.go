package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net"
	"os"
	"path/filepath"

	"github.com/wqfc09/unimi/core/contract/errs"
	role "github.com/wqfc09/unimi/core/contract/roles/sandbox"
	"github.com/wqfc09/unimi/plugins/sandbox/runtimebroker"
)

const (
	linuxRuntimeRoot      = "/run/unimi"
	linuxScratchRoot      = "/run/unimi-tmp"
	linuxRuntimeSocket    = linuxRuntimeRoot + "/agent.sock"
	linuxScopeSocket      = linuxRuntimeRoot + "/scope.sock"
	linuxRuntimeSocketEnv = "UNIMI_RUNTIME_SOCKET"
	linuxRuntimeTokenEnv  = "UNIMI_RUNTIME_TOKEN"
	linuxScopeSocketEnv   = "UNIMI_T3_SCOPE_SOCKET_PATH"
	linuxScopeHelperEnv   = "UNIMI_T3_SCOPE_HELPER_PATH"
)

// LinuxRuntimeEndpoint 是私有控制查询的秘密结果，调用者不得写入普通日志或持久配置。
type LinuxRuntimeEndpoint struct {
	CoreSocket      string              `json:"core_socket"`
	Token           string              `json:"token"`
	State           runtimebroker.State `json:"state"`
	ScopeSocketPath string              `json:"scope_socket_path,omitempty"`
	ScopeHelperPath string              `json:"scope_helper_path,omitempty"`
}

type linuxRuntimeChannel struct {
	broker       *runtimebroker.Broker
	token        string
	coreSocket   string
	workerSocket string
	done         chan struct{}
}

func newLinuxRuntimeChannel(dir string) (*linuxRuntimeChannel, error) {
	if err := privateLinuxSupervisorPath(dir, true); err != nil {
		return nil, err
	}
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		return nil, err
	}
	r := &linuxRuntimeChannel{token: hex.EncodeToString(random[:]), coreSocket: filepath.Join(dir, "runtime-core.sock"), workerSocket: filepath.Join(dir, "runtime-worker.sock"), done: make(chan struct{})}
	core, err := net.ListenUnix("unix", &net.UnixAddr{Name: r.coreSocket, Net: "unix"})
	if err != nil {
		return nil, err
	}
	worker, err := net.ListenUnix("unix", &net.UnixAddr{Name: r.workerSocket, Net: "unix"})
	if err != nil {
		_ = core.Close()
		return nil, err
	}
	for _, path := range []string{r.coreSocket, r.workerSocket} {
		if err := os.Chmod(path, 0600); err != nil {
			_ = core.Close()
			_ = worker.Close()
			return nil, err
		}
	}
	r.broker, err = runtimebroker.New(core, worker, r.token)
	if err != nil {
		_ = core.Close()
		_ = worker.Close()
		return nil, err
	}
	go func() {
		defer close(r.done)
		_ = r.broker.Serve(context.Background())
	}()
	return r, nil
}

func (r *linuxRuntimeChannel) access() (LinuxRuntimeEndpoint, error) {
	state := r.broker.State()
	if state.Closed {
		return LinuxRuntimeEndpoint{}, errs.New(errs.Unavailable, "runtime_channel_closed", "运行时连接代理已经关闭")
	}
	return LinuxRuntimeEndpoint{CoreSocket: r.coreSocket, Token: r.token, State: state}, nil
}

func (r *linuxRuntimeChannel) close() {
	_ = r.broker.Close()
	<-r.done
}

func validateLinuxRuntimeView(view role.View) error {
	for _, layer := range [][]string{view.ReadOnly, view.ReadWrite, view.Hidden} {
		for _, path := range layer {
			if contains(path, linuxRuntimeRoot) || contains(linuxRuntimeRoot, path) {
				return errs.New(errs.InvalidInput, "reserved_runtime_path", "用户视图不能覆盖、隐藏或位于运行时保留目录 /run/unimi 内")
			}
		}
	}
	return nil
}

func (r *linuxRuntimeChannel) arguments(args []string, env map[string]string) ([]string, error) {
	args, err := r.mountArguments(args, env, nil)
	if err != nil {
		return nil, err
	}
	return append(args, "--setenv", linuxRuntimeSocketEnv, linuxRuntimeSocket, "--setenv", linuxRuntimeTokenEnv, r.token), nil
}

func (r *linuxRuntimeChannel) mountArguments(args []string, env map[string]string, extraMounts []string) ([]string, error) {
	for _, key := range []string{linuxRuntimeSocketEnv, linuxRuntimeTokenEnv, linuxScopeSocketEnv, linuxScopeHelperEnv} {
		if _, exists := env[key]; exists {
			return nil, errs.New(errs.InvalidInput, "reserved_runtime_environment", "调用者不能覆盖运行时连接环境变量")
		}
	}
	if r.broker.State().Closed {
		return nil, errs.New(errs.Unavailable, "runtime_channel_closed", "运行时连接代理已经关闭")
	}
	args = append(args, "--dir", "/run", "--tmpfs", linuxRuntimeRoot, "--ro-bind", r.workerSocket, linuxRuntimeSocket)
	args = append(args, extraMounts...)
	return append(args, "--remount-ro", linuxRuntimeRoot), nil
}
