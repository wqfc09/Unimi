package sandbox

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"syscall"

	role "github.com/wqfc09/unimi/core/contract/roles/sandbox"
	"golang.org/x/sys/unix"
)

// runLinuxEgressBubblewrap 留在 cgroup 中写匿名管道，避免将原 argv/env 放入 bwrap 参数。
func runLinuxEgressBubblewrap(worker linuxWorkerSetup) error {
	payload, err := json.Marshal(worker.Egress)
	if err != nil {
		return err
	}
	input, output, err := os.Pipe()
	if err != nil {
		return err
	}
	defer input.Close()
	defer output.Close()
	command := exec.Command(worker.Executable, worker.Args...)
	command.Env = []string{}
	command.Stdin, command.Stdout, command.Stderr = input, os.Stdout, os.Stderr
	if err = command.Start(); err != nil {
		return fmt.Errorf("sandbox launcher start failed: %w", err)
	}
	input.Close()
	written := make(chan error, 1)
	go func() { _, err := output.Write(payload); output.Close(); written <- err }()
	waitErr := command.Wait()
	output.Close()
	writeErr := <-written
	if waitErr != nil {
		return fmt.Errorf("sandbox launcher failed: %w", waitErr)
	}
	if writeErr != nil {
		return fmt.Errorf("sandbox command pipe write failed")
	}
	return nil
}

type linuxEgressCommand struct {
	Argv  []string          `json:"argv"`
	Env   map[string]string `json:"env"`
	View  role.View         `json:"view"`
	Proxy bool              `json:"proxy"`
}

// runLinuxEgressCommand 位于隔离网络内，所有启动秘密来自一次性匿名管道。
func runLinuxEgressCommand() error {
	input := os.Stdin
	var setup linuxEgressCommand
	decoder := json.NewDecoder(io.LimitReader(input, 1<<20))
	decoder.DisallowUnknownFields()
	err := decoder.Decode(&setup)
	input.Close()
	if err != nil {
		return fmt.Errorf("invalid egress command payload")
	}
	if len(setup.Argv) == 0 {
		return fmt.Errorf("empty egress command")
	}
	commandEnv := make(map[string]string, len(setup.Env)+1)
	for key, value := range setup.Env {
		commandEnv[key] = value
	}
	commandEnv["TMPDIR"] = linuxScratchRoot
	env := make([]string, 0, len(commandEnv))
	for key, value := range commandEnv {
		env = append(env, key+"="+value)
	}
	if setup.Proxy {
		relay, err := newLinuxEgressRelay(linuxEgressSocket)
		if err != nil {
			return err
		}
		defer relay.close()
		env = linuxEgressEnvironment(commandEnv, relay.listener.Addr().String())
	}
	// Landlock 限制调用线程；fork/exec 必须一直留在该线程，不能交给另一 goroutine。
	// 返回时仍保持锁，Go 运行时会销毁该线程，避免把带有限制的线程重新交给其他工作。
	runtime.LockOSThread()
	if err := unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0); err != nil {
		return fmt.Errorf("protect trusted launcher memory: %w", err)
	}
	if err := applyLinuxConfinement(setup.View); err != nil {
		return err
	}
	if !setup.Proxy {
		input, err := unix.Open("/dev/null", unix.O_RDONLY, 0)
		if err != nil {
			return fmt.Errorf("sandbox stdin: %w", err)
		}
		if input != 0 {
			err = unix.Dup3(input, 0, 0)
			unix.Close(input)
			if err != nil {
				return fmt.Errorf("sandbox stdin: %w", err)
			}
		}
		return syscall.Exec(setup.Argv[0], setup.Argv, env)
	}
	command := exec.Command(setup.Argv[0], setup.Argv[1:]...)
	command.Env = env
	// 启动管道已经消费并关闭；当前无交互stdin接口，子进程使用/dev/null。
	command.Stdout, command.Stderr = os.Stdout, os.Stderr
	if err = command.Run(); err != nil {
		return fmt.Errorf("sandbox command failed: %w", err)
	}
	return nil
}
