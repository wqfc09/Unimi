package sandbox

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

type linuxAgentScope struct {
	unit, thread, path        string
	stopped, removed, entered bool
}

type linuxScopeRequest struct {
	Op     string `json:"op"`
	Thread string `json:"thread,omitempty"`
	Unit   string `json:"unit,omitempty"`
}

type linuxScopeResponse struct {
	OK        bool   `json:"ok"`
	Unit      string `json:"unit,omitempty"`
	Killed    bool   `json:"killed"`
	OOMKilled bool   `json:"oom_killed"`
	Cleared   bool   `json:"cleared"`
	Error     string `json:"error,omitempty"`
}

type linuxScopeServer struct {
	mu                sync.Mutex
	root, socket      string
	runtimeMembership string
	listener          *net.UnixListener
	closed            bool
	controllersReady  bool
	byThread          map[string]*linuxAgentScope
	byUnit            map[string]*linuxAgentScope
}

func newLinuxScopeServer(dir, root string) (*linuxScopeServer, error) {
	runtimePath := filepath.Join(root, "runtime")
	if err := os.Mkdir(runtimePath, 0700); err != nil {
		return nil, err
	}
	membership, err := linuxCgroupMembershipPath(runtimePath)
	if err != nil {
		return nil, err
	}
	socket := filepath.Join(dir, "scope.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(socket, 0600); err != nil {
		listener.Close()
		return nil, err
	}
	server := &linuxScopeServer{root: root, socket: socket, runtimeMembership: membership, listener: listener, byThread: make(map[string]*linuxAgentScope), byUnit: make(map[string]*linuxAgentScope)}
	go func() {
		for {
			conn, err := listener.AcceptUnix()
			if err != nil {
				return
			}
			server.serve(conn)
		}
	}()
	return server, nil
}

func (s *linuxScopeServer) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.closed = true
		s.listener.Close()
	}
}

func (s *linuxScopeServer) serve(conn *net.UnixConn) {
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	response, err := s.request(conn)
	if err != nil {
		response = linuxScopeResponse{Error: err.Error()}
	} else {
		response.OK = true
	}
	json.NewEncoder(conn).Encode(response)
}

func (s *linuxScopeServer) request(conn *net.UnixConn) (linuxScopeResponse, error) {
	peer, err := linuxScopePeer(conn)
	if err != nil {
		return linuxScopeResponse{}, err
	}
	if peer.Uid != uint32(os.Getuid()) {
		return linuxScopeResponse{}, fmt.Errorf("scope peer uid mismatch")
	}
	var request linuxScopeRequest
	decoder := json.NewDecoder(io.LimitReader(conn, 16<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		return linuxScopeResponse{}, fmt.Errorf("invalid scope request: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return linuxScopeResponse{}, fmt.Errorf("scope service is closed")
	}
	if err := linuxScopePeerMembership(int(peer.Pid), s.runtimeMembership); err != nil {
		return linuxScopeResponse{}, err
	}
	if request.Op == "create" || request.Op == "kill" || request.Op == "oom" || request.Op == "clear" {
		if request.Thread == "" || len(request.Thread) > 256 || strings.ContainsAny(request.Thread, "\x00\r\n") || request.Unit != "" {
			return linuxScopeResponse{}, fmt.Errorf("scope requires a thread identity and no unit")
		}
	} else if (request.Op == "enter" || request.Op == "stop") && (request.Unit == "" || request.Thread != "") {
		return linuxScopeResponse{}, fmt.Errorf("scope requires a unit and no thread")
	}
	response := linuxScopeResponse{}
	switch request.Op {
	case "create":
		unit, err := s.create(request.Thread)
		response.Unit = unit
		return response, err
	case "enter":
		return response, s.enter(conn, int(peer.Pid), request.Unit)
	case "stop":
		scope, exists := s.byUnit[request.Unit]
		if !exists {
			return response, fmt.Errorf("unknown scope unit")
		}
		return response, s.stop(scope, true)
	case "kill", "oom", "clear":
		scope, exists := s.byThread[request.Thread]
		if !exists {
			return response, nil // 注册表确认没有此线程的资源，空状态是幂等结果。
		}
		switch request.Op {
		case "kill":
			populated, err := linuxCgroupPopulated(scope.path)
			if err != nil {
				return response, err
			}
			err = s.stop(scope, false)
			response.Killed = populated && err == nil
			return response, err
		case "oom":
			count, err := linuxScopeOOMCount(scope.path)
			response.OOMKilled = count > 0
			return response, err
		case "clear":
			if err := s.remove(scope); err != nil {
				return response, err
			}
			delete(s.byThread, request.Thread)
			response.Cleared = true
			return response, nil
		}
	}
	return response, fmt.Errorf("unknown scope operation")
}

func (s *linuxScopeServer) create(thread string) (string, error) {
	if old, exists := s.byThread[thread]; exists {
		if !old.stopped {
			return "", fmt.Errorf("thread already has an active scope")
		}
		if err := s.remove(old); err != nil {
			return "", err
		}
		delete(s.byThread, thread)
	}
	if !s.controllersReady {
		data, err := os.ReadFile(filepath.Join(s.root, "cgroup.controllers"))
		if err != nil {
			return "", err
		}
		controllers := make(map[string]bool)
		for _, value := range strings.Fields(string(data)) {
			controllers[value] = true
		}
		if !controllers["memory"] {
			return "", fmt.Errorf("agent scopes require delegated memory controller for OOM observation")
		}
		setting := "+memory"
		if controllers["pids"] {
			setting += " +pids"
		}
		// root 始终为空，只为本次新建层次启用控制器；宿主父组保持原状。
		if err := os.WriteFile(filepath.Join(s.root, "cgroup.subtree_control"), []byte(setting), 0); err != nil {
			return "", fmt.Errorf("enable sandbox scope controllers: %w", err)
		}
		s.controllersReady = true
	}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	unit := hex.EncodeToString(random[:])
	path := filepath.Join(s.root, "agent-"+unit)
	if err := os.Mkdir(path, 0700); err != nil {
		return "", err
	}
	if _, err := linuxScopeOOMCount(path); err != nil {
		os.Remove(path)
		return "", fmt.Errorf("scope OOM events unavailable: %w", err)
	}
	if err := os.WriteFile(filepath.Join(path, "memory.oom.group"), []byte("1"), 0); err != nil {
		os.Remove(path)
		return "", fmt.Errorf("scope OOM grouping unavailable: %w", err)
	}
	scope := &linuxAgentScope{unit: unit, thread: thread, path: path}
	s.byThread[thread], s.byUnit[unit] = scope, scope
	return unit, nil
}

func (s *linuxScopeServer) enter(conn *net.UnixConn, pid int, unit string) error {
	scope, exists := s.byUnit[unit]
	if !exists || scope.stopped || scope.removed || scope.entered {
		return fmt.Errorf("scope is not accepting a command")
	}
	file, err := os.OpenFile(filepath.Join(scope.path, "cgroup.procs"), os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer file.Close()
	if _, _, err := conn.WriteMsgUnix([]byte("{\"enter\":true}\n"), unix.UnixRights(int(file.Fd())), nil); err != nil {
		return err
	}
	// 直到 helper 已写入 0、关闭控制 FD 并确认迁移，stop/kill 才能取得互斥锁。
	var entered struct {
		Entered bool `json:"entered"`
	}
	if err := json.NewDecoder(io.LimitReader(conn, 1024)).Decode(&entered); err != nil || !entered.Entered {
		scope.stopped = true
		if stopErr := s.stop(scope, false); stopErr != nil {
			return fmt.Errorf("scope entry unconfirmed; stop also failed: %w", stopErr)
		}
		if removeErr := s.remove(scope); removeErr != nil {
			return fmt.Errorf("scope entry unconfirmed; removal failed: %w", removeErr)
		}
		return fmt.Errorf("scope entry unconfirmed")
	}
	membership, err := linuxCgroupMembershipPath(scope.path)
	if err != nil {
		return err
	}
	if err := linuxScopePeerMembership(pid, membership); err != nil {
		return fmt.Errorf("scope migration not confirmed: %w", err)
	}
	scope.entered = true
	return nil
}

func (s *linuxScopeServer) stop(scope *linuxAgentScope, graceful bool) error {
	scope.stopped = true
	if scope.removed {
		if _, err := os.Stat(scope.path); os.IsNotExist(err) {
			return nil
		} else if err != nil {
			return err
		}
		return fmt.Errorf("removed scope directory unexpectedly exists")
	}
	if graceful {
		if err := linuxScopeSignal(scope.path, unix.SIGTERM); err != nil {
			return err
		}
		if empty, err := linuxScopeWaitEmpty(scope.path, time.Second); err != nil || empty {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(scope.path, "cgroup.kill"), []byte("1"), 0); err != nil {
		return err
	}
	if empty, err := linuxScopeWaitEmpty(scope.path, 2*time.Second); err != nil {
		return err
	} else if !empty {
		return fmt.Errorf("scope still populated after kill")
	}
	return nil
}

func (s *linuxScopeServer) remove(scope *linuxAgentScope) error {
	if scope.removed {
		return s.stop(scope, false)
	}
	populated, err := linuxCgroupPopulated(scope.path)
	if err != nil {
		return err
	}
	if populated {
		return fmt.Errorf("scope still populated; stop or kill it before clear")
	}
	if err := os.Remove(scope.path); err != nil {
		return err
	}
	scope.stopped, scope.removed = true, true
	return nil
}

func linuxScopeWaitEmpty(path string, timeout time.Duration) (bool, error) {
	deadline := time.Now().Add(timeout)
	for {
		populated, err := linuxCgroupPopulated(path)
		if err != nil || !populated {
			return !populated && err == nil, err
		}
		if !time.Now().Before(deadline) {
			return false, nil
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func linuxScopeOOMCount(path string) (uint64, error) {
	data, err := os.ReadFile(filepath.Join(path, "memory.events"))
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "oom_kill" {
			return strconv.ParseUint(fields[1], 10, 64)
		}
	}
	return 0, fmt.Errorf("scope memory.events lacks oom_kill")
}

func linuxScopeSignal(path string, signal unix.Signal) error {
	data, err := os.ReadFile(filepath.Join(path, "cgroup.procs"))
	if err != nil {
		return err
	}
	membership, err := linuxCgroupMembershipPath(path)
	if err != nil {
		return err
	}
	for _, field := range strings.Fields(string(data)) {
		pid, err := strconv.Atoi(field)
		if err != nil || pid <= 0 {
			return fmt.Errorf("invalid scope cgroup pid")
		}
		fd, err := unix.PidfdOpen(pid, 0)
		if errors.Is(err, unix.ESRCH) {
			continue
		}
		if err != nil {
			return err
		}
		// 先固定进程身份，再检查成员；数字 PID 重用不会把信号发给宿主其他进程。
		if err := linuxScopePeerMembership(pid, membership); err != nil {
			unix.Close(fd)
			if os.IsNotExist(err) {
				continue
			}
			return err
		}
		err = unix.PidfdSendSignal(fd, signal, nil, 0)
		unix.Close(fd)
		if err != nil && !errors.Is(err, unix.ESRCH) {
			return err
		}
	}
	return nil
}

func linuxScopePeer(conn *net.UnixConn) (*unix.Ucred, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return nil, err
	}
	var peer *unix.Ucred
	var peerErr error
	if err := raw.Control(func(fd uintptr) { peer, peerErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED) }); err != nil {
		return nil, err
	}
	return peer, peerErr
}

func linuxScopePeerMembership(pid int, expected string) error {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
	if err != nil {
		return err
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "0::") && strings.TrimPrefix(line, "0::") == expected {
			return nil
		}
	}
	return fmt.Errorf("scope peer is outside the permitted cgroup")
}

func linuxCgroupMembershipPath(path string) (string, error) {
	file, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return "", err
	}
	defer file.Close()
	var mountpoint, root string
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		parts := strings.Split(scanner.Text(), " - ")
		if len(parts) != 2 || !strings.HasPrefix(parts[1], "cgroup2 ") {
			continue
		}
		fields := strings.Fields(parts[0])
		if len(fields) < 5 {
			return "", fmt.Errorf("invalid cgroup mountinfo")
		}
		decode := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
		point := decode.Replace(fields[4])
		if (point == "/" || contains(point, path)) && len(point) > len(mountpoint) {
			mountpoint, root = point, decode.Replace(fields[3])
		}
	}
	if err := scanner.Err(); err != nil {
		return "", err
	}
	if mountpoint == "" {
		return "", fmt.Errorf("scope cgroup mount unavailable")
	}
	relative, err := filepath.Rel(mountpoint, path)
	if err != nil {
		return "", err
	}
	return filepath.Join(root, relative), nil
}

func removeLinuxCgroupTree(path string) error {
	entries, err := os.ReadDir(path)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() {
			if err := removeLinuxCgroupTree(filepath.Join(path, entry.Name())); err != nil {
				return err
			}
		}
	}
	return os.Remove(path)
}

func linuxCgroupProcesses(path string) ([]int, error) {
	var pids []int
	err := filepath.WalkDir(path, func(group string, entry os.DirEntry, err error) error {
		if err != nil || !entry.IsDir() {
			return err
		}
		data, err := os.ReadFile(filepath.Join(group, "cgroup.procs"))
		if err != nil {
			return err
		}
		for _, field := range strings.Fields(string(data)) {
			pid, err := strconv.Atoi(field)
			if err != nil || pid <= 0 {
				return fmt.Errorf("invalid sandbox cgroup process")
			}
			pids = append(pids, pid)
		}
		return nil
	})
	return pids, err
}
