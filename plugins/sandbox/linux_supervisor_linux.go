package sandbox

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	role "github.com/wqfc09/unimi/core/contract/roles/sandbox"
)

type linuxSupervisor struct {
	setup   linuxSupervisorSetup
	cgroup  string
	started bool
	stopped bool
	runtime *linuxRuntimeChannel
	egress  *linuxEgressChannel
	scopes  *linuxScopeServer
}

type linuxWorkerSetup struct {
	Executable string              `json:"executable"`
	Args       []string            `json:"args"`
	Egress     *linuxEgressCommand `json:"egress,omitempty"`
}

// RunLinuxSupervisor 是独立 helper 的入口；worker 子命令仅消费父进程传入的文件描述符。
func RunLinuxSupervisor(args []string) error {
	if len(args) > 0 && args[0] == "scope-exec" {
		return runLinuxScopeExec(args[1:])
	}
	if len(args) == 1 && args[0] == "egress-relay" {
		return runLinuxEgressCommand()
	}
	if len(args) == 1 && args[0] == "worker" {
		return runLinuxWorker()
	}
	if len(args) != 2 || args[0] != "serve" {
		return fmt.Errorf("usage: unimi-sandbox serve /private/runtime/config.json")
	}
	data, err := os.ReadFile(args[1])
	if err != nil {
		return err
	}
	var setup linuxSupervisorSetup
	if err := json.Unmarshal(data, &setup); err != nil {
		return err
	}
	dir := filepath.Dir(setup.Handle.Socket)
	if args[1] != filepath.Join(dir, "config.json") {
		return fmt.Errorf("configuration must be in the private control directory")
	}
	if err := privateLinuxSupervisorPath(dir, true); err != nil {
		return err
	}
	if len(setup.Handle.ID) != 32 || strings.ContainsAny(setup.Handle.ID, "/\\.") {
		return fmt.Errorf("invalid supervisor identity")
	}
	if err := validateLinuxSupervisorSpec(setup.Spec); err != nil {
		return err
	}
	view, err := validateView(setup.Spec.View)
	if err != nil {
		return err
	}
	setup.Spec.View = view
	if err := linuxControlViewCheck(view, dir, setup.Config.CgroupParent); err != nil {
		return err
	}
	var stat syscall.Statfs_t
	if err := syscall.Statfs(setup.Config.CgroupParent, &stat); err != nil {
		return err
	}
	if uint64(stat.Type) != 0x63677270 {
		return fmt.Errorf("cgroup parent must be on a delegated cgroup v2 filesystem")
	}
	s := &linuxSupervisor{setup: setup, cgroup: filepath.Join(setup.Config.CgroupParent, "unimi-"+setup.Handle.ID)}
	if err := os.Mkdir(s.cgroup, 0700); err != nil {
		return err
	}
	// 初始化失败时只删除本次创建且为空的 cgroup，不触碰父级或既有 cgroup。
	defer func() {
		if populated, err := linuxCgroupPopulated(s.cgroup); err == nil && !populated {
			_ = removeLinuxCgroupTree(s.cgroup)
		}
	}()
	for _, name := range []string{"cgroup.procs", "cgroup.kill"} {
		file, err := os.OpenFile(filepath.Join(s.cgroup, name), os.O_WRONLY, 0)
		if err != nil {
			return fmt.Errorf("delegated %s unavailable: %w", name, err)
		}
		_ = file.Close()
	}
	if _, err := linuxCgroupPopulated(s.cgroup); err != nil {
		return err
	}
	if err := configureLinuxCgroupLimits(s.cgroup, setup.Spec.Limits); err != nil {
		return err
	}
	s.scopes, err = newLinuxScopeServer(dir, s.cgroup)
	if err != nil {
		return err
	}
	defer s.scopes.close()
	s.runtime, err = newLinuxRuntimeChannel(dir)
	if err != nil {
		return err
	}
	defer s.runtime.close()
	defer func() {
		if s.egress != nil {
			s.egress.close()
		}
	}()
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: setup.Handle.Socket, Net: "unix"})
	if err != nil {
		return err
	}
	defer listener.Close()
	if err := os.Chmod(setup.Handle.Socket, 0600); err != nil {
		return err
	}
	s.setup.Handle.PID = os.Getpid()
	for {
		conn, err := listener.AcceptUnix()
		if err != nil {
			return err
		}
		closeSupervisor := s.serveConnection(conn)
		_ = conn.Close()
		if closeSupervisor {
			return nil
		}
	}
}

func linuxControlViewCheck(view role.View, controlDir, cgroupParent string) error {
	controls := []string{controlDir, cgroupParent}
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return err
	}
	for _, line := range strings.Split(string(data), "\n") {
		parts := strings.Split(line, " - ")
		if len(parts) != 2 || !strings.HasPrefix(parts[1], "cgroup2 ") {
			continue
		}
		fields := strings.Fields(parts[0])
		if len(fields) < 5 {
			return fmt.Errorf("malformed cgroup mountinfo")
		}
		controls = append(controls, strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`).Replace(fields[4]))
	}
	for _, path := range append(append([]string{}, view.ReadOnly...), view.ReadWrite...) {
		for _, control := range controls {
			if contains(path, control) || contains(control, path) {
				return errs.New(errs.Precondition, "control_path_exposed", "沙箱可见层不能覆盖监督器控制目录或 cgroup 文件系统")
			}
		}
	}
	return nil
}

func (s *linuxSupervisor) serveConnection(conn *net.UnixConn) bool {
	_ = conn.SetDeadline(time.Now().Add(14 * time.Second))
	response := linuxSupervisorResponse{Handle: s.setup.Handle}
	var operationErr error
	closeSupervisor := false
	if err := linuxPeerCheck(conn); err != nil {
		operationErr = errs.Wrap(err, errs.PermissionDenied, "supervisor_peer_denied", "控制 socket 只接受同一用户")
	} else {
		var request linuxSupervisorRequest
		decoder := json.NewDecoder(io.LimitReader(conn, 1<<20))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&request); err != nil {
			operationErr = errs.Wrap(err, errs.InvalidInput, "invalid_supervisor_request", "无效的监督器请求")
		} else if request.ID != s.setup.Handle.ID {
			operationErr = errs.New(errs.PermissionDenied, "supervisor_identity_denied", "监督器身份不匹配")
		} else {
			switch request.Op {
			case "inspect":
				response.Observed, operationErr = s.inspect()
			case "runtime-access":
				var endpoint LinuxRuntimeEndpoint
				endpoint, operationErr = s.runtime.access()
				if operationErr == nil {
					if s.scopes != nil {
						endpoint.ScopeSocketPath, endpoint.ScopeHelperPath = linuxScopeSocket, linuxEgressHelper
					}
					response.Runtime = &endpoint
				}
			case "start":
				response.Process, operationErr = s.start(request.Argv, request.Env)
			case "stop":
				if request.GraceMS < 0 || request.GraceMS > 10000 {
					operationErr = errs.New(errs.InvalidInput, "invalid_stop_timeout", "停止确认期限须在 0 到 10000 毫秒内")
				} else {
					operationErr = s.stop(time.Duration(request.GraceMS) * time.Millisecond)
				}
			case "close":
				var observed role.Observed
				observed, operationErr = s.inspect()
				if operationErr == nil && observed.Alive {
					operationErr = errs.New(errs.Precondition, "supervisor_still_populated", "必须先停止并确认整棵进程树已空")
				}
				if operationErr == nil {
					s.runtime.close()
					if s.egress != nil {
						s.egress.close()
					}
					if s.scopes != nil {
						s.scopes.close()
					}
					operationErr = removeLinuxCgroupTree(s.cgroup)
					closeSupervisor = operationErr == nil
				}
			default:
				operationErr = errs.New(errs.InvalidInput, "invalid_supervisor_operation", "不支持的监督器操作")
			}
		}
	}
	if operationErr != nil {
		response.Code = errs.Unavailable
		var typed *errs.Error
		if errors.As(operationErr, &typed) {
			response.Code = typed.Code
		}
		response.Error = operationErr.Error()
	}
	_ = json.NewEncoder(conn).Encode(response)
	return closeSupervisor
}

func linuxPeerCheck(conn *net.UnixConn) error {
	raw, err := conn.SyscallConn()
	if err != nil {
		return err
	}
	var peer *syscall.Ucred
	var credentialErr error
	if err := raw.Control(func(fd uintptr) {
		peer, credentialErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return err
	}
	if credentialErr != nil {
		return credentialErr
	}
	if peer.Uid != uint32(os.Getuid()) {
		return fmt.Errorf("peer uid mismatch")
	}
	return nil
}

func (s *linuxSupervisor) inspect() (role.Observed, error) {
	if s.scopes != nil {
		s.scopes.mu.Lock()
		defer s.scopes.mu.Unlock()
	}
	populated, err := linuxCgroupPopulated(s.cgroup)
	if err != nil {
		return role.Observed{}, errs.Wrap(err, errs.Unavailable, "cgroup_observation_failed", "无法观察专属 cgroup")
	}
	pids, err := linuxCgroupProcesses(s.cgroup)
	if err != nil {
		return role.Observed{}, errs.Wrap(err, errs.Unavailable, "cgroup_process_observation_failed", "无法读取专属 cgroup 进程")
	}
	observed := role.Observed{Alive: populated}
	for _, pid := range pids {
		observed.Processes = append(observed.Processes, role.ProcRef{PID: pid})
	}
	return observed, nil
}

func linuxCgroupPopulated(path string) (bool, error) {
	file, err := os.Open(filepath.Join(path, "cgroup.events"))
	if err != nil {
		return false, err
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) == 2 && fields[0] == "populated" {
			switch fields[1] {
			case "0":
				return false, nil
			case "1":
				return true, nil
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return false, err
	}
	return false, fmt.Errorf("cgroup.events lacks a valid populated value")
}

func (s *linuxSupervisor) stop(grace time.Duration) error {
	if grace < 0 || grace > 10*time.Second {
		return errs.New(errs.InvalidInput, "invalid_stop_timeout", "停止确认期限须在 0 到 10 秒内")
	}
	s.stopped = true
	if s.runtime != nil {
		s.runtime.close()
	}
	if s.egress != nil {
		s.egress.close()
	}
	if s.scopes != nil {
		s.scopes.close()
	}
	if err := os.WriteFile(filepath.Join(s.cgroup, "cgroup.kill"), []byte("1"), 0); err != nil {
		return errs.Wrap(err, errs.UnknownOutcome, "cgroup_kill_failed", "无法通过 cgroup.kill 确认整树停止")
	}
	deadline := time.Now().Add(grace)
	for {
		populated, err := linuxCgroupPopulated(s.cgroup)
		if err != nil {
			return errs.Wrap(err, errs.UnknownOutcome, "cgroup_stop_observation_failed", "结束请求后无法观察 cgroup.events")
		}
		if !populated {
			return nil
		}
		if !time.Now().Before(deadline) {
			return errs.New(errs.UnknownOutcome, "cgroup_still_populated", "结束请求后尚未确认 populated=0")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (s *linuxSupervisor) start(argv []string, env map[string]string) (role.ProcRef, error) {
	if s.started || s.stopped {
		return role.ProcRef{}, errs.New(errs.Conflict, "worker_already_started", "本监督器已经启动过工作进程，请通过 Inspect 对账")
	}
	if len(argv) == 0 {
		return role.ProcRef{}, errs.New(errs.InvalidInput, "empty_worker_command", "工作进程命令不能为空")
	}
	executable, err := canonicalPath(argv[0])
	if err != nil {
		return role.ProcRef{}, err
	}
	visible := false
	for _, path := range append(append([]string{}, s.setup.Spec.View.ReadOnly...), s.setup.Spec.View.ReadWrite...) {
		visible = visible || contains(path, executable)
	}
	for _, hidden := range s.setup.Spec.View.Hidden {
		if contains(hidden, executable) {
			visible = false
		}
	}
	if !visible {
		return role.ProcRef{}, errs.New(errs.InvalidInput, "worker_not_visible", "工作进程必须处于沙箱显式可见视图")
	}
	plan, err := planBubblewrap(s.setup.Spec, s.setup.Spec.View)
	if err != nil {
		return role.ProcRef{}, err
	}
	aliases, err := linuxLoaderAliases(s.setup.Spec.View)
	if err != nil {
		return role.ProcRef{}, err
	}
	plan.Args = append(plan.Args, aliases...)
	for key, value := range env {
		if key == "" || strings.ContainsAny(key, "=\x00") || strings.ContainsRune(value, 0) {
			return role.ProcRef{}, errs.New(errs.InvalidInput, "invalid_worker_environment", "环境变量名称或值无效")
		}
	}
	worker := linuxWorkerSetup{Executable: s.setup.Config.BubblewrapPath}
	mounts := []string{"--ro-bind", s.setup.Config.HelperPath, linuxEgressHelper}
	if s.setup.Spec.Network.Policy != "none" {
		s.egress, err = newLinuxEgressChannel(filepath.Dir(s.setup.Handle.Socket), s.setup.Spec.Network, s.setup.Config.UnimiEndpoints)
		if err != nil {
			return role.ProcRef{}, err
		}
		channel := s.egress
		defer func() {
			if !s.started {
				channel.close()
			}
		}()
		proxyMounts, mountErr := s.egress.mounts(s.setup.Config.HelperPath)
		if mountErr != nil {
			return role.ProcRef{}, mountErr
		}
		mounts = proxyMounts
	}
	if s.scopes != nil {
		mounts = append(mounts, "--ro-bind", s.scopes.socket, linuxScopeSocket)
	}
	plan.Args, err = s.runtime.mountArguments(plan.Args, env, mounts)
	if err != nil {
		return role.ProcRef{}, err
	}
	commandEnv := make(map[string]string, len(env)+2)
	for key, value := range env {
		commandEnv[key] = value
	}
	commandEnv[linuxRuntimeSocketEnv], commandEnv[linuxRuntimeTokenEnv] = linuxRuntimeSocket, s.runtime.token
	commandEnv[linuxScopeSocketEnv], commandEnv[linuxScopeHelperEnv] = linuxScopeSocket, linuxEgressHelper
	worker.Egress = &linuxEgressCommand{Argv: append([]string{executable}, argv[1:]...), Env: commandEnv, View: s.setup.Spec.View, Proxy: s.setup.Spec.Network.Policy != "none"}
	plan.Args = append(plan.Args, "--", linuxEgressHelper, "egress-relay")
	worker.Args = plan.Args
	data, err := json.Marshal(worker)
	if err != nil {
		return role.ProcRef{}, err
	}
	if len(data) > 1<<20 {
		return role.ProcRef{}, errs.New(errs.InvalidInput, "worker_payload_too_large", "工作进程启动参数超过 1 MiB")
	}
	dir := filepath.Dir(s.setup.Handle.Socket)
	group := s.cgroup
	if s.scopes != nil {
		group = filepath.Join(s.cgroup, "runtime")
	}
	procs, err := os.OpenFile(filepath.Join(group, "cgroup.procs"), os.O_WRONLY, 0)
	if err != nil {
		return role.ProcRef{}, err
	}
	defer procs.Close()
	log, err := os.OpenFile(filepath.Join(dir, "worker.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return role.ProcRef{}, err
	}
	defer log.Close()
	cmd := exec.Command(s.setup.Config.HelperPath, "worker")
	cmd.Env = []string{}
	cmd.Stdout, cmd.Stderr = log, log
	if err := sendLinuxWorkerSetup(cmd, procs, data); err != nil {
		if cmd.Process == nil {
			return role.ProcRef{}, err
		}
		s.started = true
		_ = s.stop(2 * time.Second)
		return role.ProcRef{}, errs.New(errs.UnknownOutcome, "worker_membership_unconfirmed", "无法确认 worker 已加入 cgroup，请 Inspect/Stop 对账")
	}
	s.started = true
	go func() {
		_ = cmd.Wait()
		if s.egress != nil {
			s.egress.close()
		}
	}()
	return role.ProcRef{PID: cmd.Process.Pid}, nil
}

func runLinuxWorker() error {
	config := os.NewFile(3, "worker-setup-pipe")
	procs := os.NewFile(4, "cgroup.procs")
	ready := os.NewFile(5, "membership-ready")
	var worker linuxWorkerSetup
	if err := json.NewDecoder(io.LimitReader(config, 1<<20)).Decode(&worker); err != nil {
		return err
	}
	if _, err := procs.WriteString(strconv.Itoa(os.Getpid())); err != nil {
		return err
	}
	if err := config.Close(); err != nil {
		return err
	}
	if err := procs.Close(); err != nil {
		return err
	}
	if _, err := ready.Write([]byte{1}); err != nil {
		return err
	}
	if err := ready.Close(); err != nil {
		return err
	}
	// 所有控制 FD 已关闭，不可信代码只能继承普通日志与 /dev/null 标准输入。
	if worker.Egress != nil {
		return runLinuxEgressBubblewrap(worker)
	}
	return syscall.Exec(worker.Executable, append([]string{worker.Executable}, worker.Args...), []string{})
}
