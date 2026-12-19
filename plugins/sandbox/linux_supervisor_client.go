package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	role "github.com/wqfc09/unimi/core/contract/roles/sandbox"
	"github.com/wqfc09/unimi/plugins/sandbox/egress"
)

// LinuxSupervisorConfig 由可信装配层提供独立监督器及其已有父目录。
// 使用 NewLinuxBackend 或 NewLinuxModule 显式接入公开角色，不自动配置宿主。
type LinuxSupervisorConfig struct {
	HelperPath     string            `json:"helper_path"`
	BubblewrapPath string            `json:"bubblewrap_path"`
	CgroupParent   string            `json:"cgroup_parent"`
	RuntimeParent  string            `json:"runtime_parent"`
	UnimiEndpoints []egress.Endpoint `json:"unimi_endpoints,omitempty"`
}

type linuxSupervisorSetup struct {
	Config LinuxSupervisorConfig `json:"config"`
	Spec   role.Spec             `json:"spec"`
	Handle role.Handle           `json:"handle"`
}

type linuxSupervisorRequest struct {
	ID      string            `json:"id"`
	Op      string            `json:"op"`
	Argv    []string          `json:"argv,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	GraceMS int64             `json:"grace_ms,omitempty"`
}

type linuxSupervisorResponse struct {
	Handle   role.Handle           `json:"handle"`
	Observed role.Observed         `json:"observed"`
	Process  role.ProcRef          `json:"process"`
	Runtime  *LinuxRuntimeEndpoint `json:"runtime,omitempty"`
	Code     errs.Code             `json:"code,omitempty"`
	Error    string                `json:"error,omitempty"`
}

// CreateLinuxSupervisor 启动独立会话；调用方退出后监督器继续持有沙箱。
// 返回非空 Handle 和错误时保留运行目录，调用方应使用 Inspect 对账。
func CreateLinuxSupervisor(ctx context.Context, cfg LinuxSupervisorConfig, spec role.Spec) (role.Handle, error) {
	if runtime.GOOS != "linux" {
		return role.Handle{}, errs.New(errs.Precondition, "linux_only", "独立 cgroup 监督器仅支持 Linux")
	}
	if err := validateLinuxSupervisorSpec(spec); err != nil {
		return role.Handle{}, err
	}
	policy, err := linuxEgressPolicy(spec.Network, cfg.UnimiEndpoints)
	if err != nil {
		return role.Handle{}, err
	}
	validated, err := egress.New(policy)
	if err != nil {
		return role.Handle{}, errs.Wrap(err, errs.InvalidInput, "invalid_egress_policy", "出口授权项无效")
	}
	validated.Close()
	for _, path := range []*string{&cfg.HelperPath, &cfg.BubblewrapPath, &cfg.CgroupParent, &cfg.RuntimeParent} {
		canonical, err := canonicalPath(*path)
		if err != nil {
			return role.Handle{}, err
		}
		*path = canonical
	}
	for _, path := range []string{cfg.HelperPath, cfg.BubblewrapPath} {
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
			return role.Handle{}, errs.New(errs.Precondition, "helper_not_executable", "监督器与 bubblewrap 必须是可执行普通文件")
		}
	}
	dir, err := os.MkdirTemp(cfg.RuntimeParent, "unimi-sandbox-")
	if err != nil {
		return role.Handle{}, err
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		_ = os.RemoveAll(dir)
		return role.Handle{}, err
	}
	h := role.Handle{ID: hex.EncodeToString(nonce[:]), Socket: filepath.Join(dir, "control.sock")}
	setup := linuxSupervisorSetup{Config: cfg, Spec: spec, Handle: h}
	data, err := json.Marshal(setup)
	if err == nil {
		err = os.WriteFile(filepath.Join(dir, "config.json"), data, 0600)
	}
	if err != nil {
		_ = os.RemoveAll(dir)
		return role.Handle{}, err
	}
	log, err := os.OpenFile(filepath.Join(dir, "supervisor.log"), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		_ = os.RemoveAll(dir)
		return role.Handle{}, err
	}
	cmd := exec.Command(cfg.HelperPath, "serve", filepath.Join(dir, "config.json"))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Env = []string{}
	cmd.Stdout, cmd.Stderr = log, log
	err = cmd.Start()
	_ = log.Close()
	if err != nil {
		_ = os.RemoveAll(dir)
		return role.Handle{}, err
	}
	h.PID = cmd.Process.Pid
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		response, callErr := linuxSupervisorCall(ctx, h, linuxSupervisorRequest{Op: "inspect"})
		if callErr == nil {
			return response.Handle, nil
		}
		select {
		case exitErr := <-exited:
			return h, errs.New(errs.Precondition, "supervisor_start_failed", fmt.Sprintf("监督器退出: %v；诊断目录 %s", exitErr, dir))
		case <-ctx.Done():
			return h, errs.Wrap(ctx.Err(), errs.UnknownOutcome, "supervisor_start_unconfirmed", "启动结果未确认，保留 Handle 与运行目录供对账")
		case <-time.After(20 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			return h, errs.New(errs.UnknownOutcome, "supervisor_start_unconfirmed", "监督器未在期限内响应，保留 Handle 与运行目录供对账")
		}
	}
}

func validateLinuxSupervisorSpec(spec role.Spec) error {
	if _, err := linuxEgressPolicy(spec.Network, nil); err != nil {
		return err
	}
	if spec.Limits.MemoryBytes < 0 || spec.Limits.Processes < 0 || spec.Limits.CPUSeconds < 0 {
		return errs.New(errs.InvalidInput, "invalid_limits", "资源限制不能为负数")
	}
	if spec.Limits.CPUSeconds != 0 {
		return errs.New(errs.Precondition, "linux_supervisor_cpu_unsupported", "监督切片尚不能兑现累计 CPU 秒数限制")
	}
	view, err := validateView(spec.View)
	if err != nil {
		return err
	}
	if err := validateLinuxRuntimeView(view); err != nil {
		return err
	}
	_, err = planBubblewrap(spec, view)
	return err
}

// StartLinuxSupervisor 每个监督器只允许启动一次，重连不会重复启动工作进程。
func StartLinuxSupervisor(ctx context.Context, h role.Handle, argv []string, env map[string]string) (role.ProcRef, error) {
	r, err := linuxSupervisorCall(ctx, h, linuxSupervisorRequest{Op: "start", Argv: argv, Env: env})
	return r.Process, err
}

func InspectLinuxSupervisor(ctx context.Context, h role.Handle) (role.Observed, error) {
	r, err := linuxSupervisorCall(ctx, h, linuxSupervisorRequest{Op: "inspect"})
	return r.Observed, err
}

// LinuxRuntimeAccess 读取同一监督器内存中的运行时端点与秘密；调用者不得持久化结果。
func LinuxRuntimeAccess(ctx context.Context, h role.Handle) (LinuxRuntimeEndpoint, error) {
	r, err := linuxSupervisorCall(ctx, h, linuxSupervisorRequest{Op: "runtime-access"})
	if err != nil {
		return LinuxRuntimeEndpoint{}, err
	}
	if r.Runtime == nil {
		return LinuxRuntimeEndpoint{}, errs.New(errs.Unavailable, "runtime_channel_unavailable", "监督器没有返回运行时端点")
	}
	return *r.Runtime, nil
}

func StopLinuxSupervisor(ctx context.Context, h role.Handle, grace time.Duration) error {
	_, err := linuxSupervisorCall(ctx, h, linuxSupervisorRequest{Op: "stop", GraceMS: grace.Milliseconds()})
	return err
}

// CloseLinuxSupervisor 仅在专属 cgroup 已空时移除它并关闭监督器。
// 私有运行目录及日志留给调用方按自己的保留策略清理。
func CloseLinuxSupervisor(ctx context.Context, h role.Handle) error {
	_, err := linuxSupervisorCall(ctx, h, linuxSupervisorRequest{Op: "close"})
	return err
}

func linuxSupervisorCall(ctx context.Context, h role.Handle, request linuxSupervisorRequest) (linuxSupervisorResponse, error) {
	var response linuxSupervisorResponse
	if err := ctx.Err(); err != nil {
		return response, err
	}
	if !filepath.IsAbs(h.Socket) || h.ID == "" {
		return response, errs.New(errs.InvalidInput, "invalid_supervisor_handle", "监督器 Handle 缺少绝对 socket 路径或身份")
	}
	if err := privateLinuxSupervisorPath(filepath.Dir(h.Socket), true); err != nil {
		return response, errs.Wrap(err, errs.Unavailable, "supervisor_directory_unavailable", "监督器目录归属或权限无法确认")
	}
	if err := privateLinuxSupervisorPath(h.Socket, false); err != nil {
		return response, errs.Wrap(err, errs.Unavailable, "supervisor_socket_unavailable", "监督器 socket 归属或权限无法确认")
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", h.Socket)
	if err != nil {
		return response, errs.Wrap(err, errs.Unavailable, "supervisor_unavailable", "无法连接监督器")
	}
	defer conn.Close()
	deadline := time.Now().Add(15 * time.Second)
	if end, ok := ctx.Deadline(); ok && end.Before(deadline) {
		deadline = end
	}
	_ = conn.SetDeadline(deadline)
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-done:
		}
	}()
	request.ID = h.ID
	if err := json.NewEncoder(conn).Encode(request); err != nil {
		return response, errs.Wrap(err, errs.UnknownOutcome, "supervisor_request_unconfirmed", "监督器请求发送结果未确认")
	}
	if err := json.NewDecoder(conn).Decode(&response); err != nil {
		code := errs.UnknownOutcome
		if request.Op == "inspect" || request.Op == "runtime-access" {
			code = errs.Unavailable
		}
		return response, errs.Wrap(err, code, "supervisor_response_unavailable", "监督器响应无法确认")
	}
	if response.Handle.ID != h.ID || response.Handle.Socket != h.Socket {
		return response, errs.New(errs.Unavailable, "supervisor_identity_mismatch", "监督器身份与 Handle 不一致")
	}
	if response.Error != "" {
		return response, errs.New(response.Code, "supervisor_operation_failed", response.Error)
	}
	return response, nil
}

func privateLinuxSupervisorPath(path string, directory bool) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Getuid()) || info.Mode().Perm()&0077 != 0 || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("路径必须由当前用户独占: %s", path)
	}
	if directory && !info.IsDir() || !directory && info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("路径类型错误: %s", path)
	}
	return nil
}
