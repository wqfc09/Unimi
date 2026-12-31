//go:build !windows

package unimissh

import (
	"os/exec"
	"os/user"
	"syscall"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/unix"
)

func bashCommand(dir, command string) (*exec.Cmd, error) {
	account, err := user.Current()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command("/bin/bash", "-c", command)
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin",
		"HOME=" + account.HomeDir, "USER=" + account.Username, "LOGNAME=" + account.Username,
		"LANG=C.UTF-8", "PWD=" + dir,
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = time.Second
	return cmd, nil
}

func processExitCode(cmd *exec.Cmd) int {
	code := cmd.ProcessState.ExitCode()
	if code < 0 {
		return 128 + int(cmd.ProcessState.Sys().(syscall.WaitStatus).Signal())
	}
	return code
}

func runExec(dir string, ch ssh.Channel, start *ssh.Request, requests <-chan *ssh.Request, command string) {
	cmd, err := bashCommand(dir, command)
	if err != nil {
		start.Reply(false, nil)
		return
	}
	// 多传一个字节供客户端区分恰好达到上限和发生截断。
	cmd.Stdout = &commandOutput{dst: ch, left: outputLimit + 1}
	cmd.Stderr = &commandOutput{dst: ch.Stderr(), left: outputLimit + 1}
	if err := cmd.Start(); err != nil {
		start.Reply(false, nil)
		return
	}
	start.Reply(true, nil)
	done := make(chan struct{})
	go func() { cmd.Wait(); close(done) }()
	timer := time.NewTimer(5 * time.Minute)
	defer timer.Stop()
	for {
		select {
		case req, ok := <-requests:
			if ok {
				req.Reply(false, nil)
				continue
			}
			unix.Kill(-cmd.Process.Pid, unix.SIGKILL)
			<-done
			return
		case <-timer.C:
			unix.Kill(-cmd.Process.Pid, unix.SIGKILL)
			<-done
			ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Code uint32 }{124}))
			return
		case <-done:
			code := processExitCode(cmd)
			ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Code uint32 }{uint32(code)}))
			return
		}
	}
}
