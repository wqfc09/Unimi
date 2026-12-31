//go:build !windows

package unimissh

import (
	"io"
	"os"
	"os/exec"
	"os/user"
	"syscall"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/unix"
)

func runCUA(dir, program string, ch ssh.Channel, start *ssh.Request, requests <-chan *ssh.Request) {
	account, err := user.Current()
	if err != nil {
		start.Reply(false, nil)
		return
	}
	// SSH 断开后即使强制终止助手，也由父进程回收该会话的临时目录。
	scratch, err := os.MkdirTemp("", "unimi-cua-")
	if err != nil {
		start.Reply(false, nil)
		return
	}
	defer os.RemoveAll(scratch)
	cmd := exec.Command(program)
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin",
		"HOME=" + account.HomeDir, "USER=" + account.Username, "LOGNAME=" + account.Username,
		"UNIMI_CUA_TMP=" + scratch, "LANG=C.UTF-8", "PWD=" + dir,
	}
	for _, key := range []string{"TMPDIR", "DISPLAY", "WAYLAND_DISPLAY", "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS"} {
		if value, ok := os.LookupEnv(key); ok {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// 独立管道让 Wait 不依赖 SSH 对端读写，也避免 Wait 提前关闭仍有尾部数据的输出。
	out, writer, err := os.Pipe()
	if err != nil {
		start.Reply(false, nil)
		return
	}
	defer out.Close()
	cmd.Stdout = writer
	in, err := cmd.StdinPipe()
	if err != nil {
		writer.Close()
		start.Reply(false, nil)
		return
	}
	err = cmd.Start()
	writer.Close()
	if err != nil {
		start.Reply(false, nil)
		return
	}
	done := make(chan struct{})
	go func() { cmd.Wait(); close(done) }()
	stop := func() {
		unix.Kill(-cmd.Process.Pid, unix.SIGKILL)
		<-done
	}
	if start.Reply(true, nil) != nil {
		stop()
		return
	}
	input := make(chan struct{})
	output := make(chan struct{})
	var subsystem struct{ Name string }
	ssh.Unmarshal(start.Payload, &subsystem)
	if subsystem.Name == cuaImages {
		var relay imageRelay
		go func() { relay.copyFrames(in, ch, true); close(input) }()
		go func() { relay.copyFrames(ch, out, false); close(output) }()
	} else {
		go func() { io.Copy(in, ch); close(input) }()
		go func() { io.Copy(ch, out); close(output) }()
	}
	closed := make(chan struct{})
	go func() { ssh.DiscardRequests(requests); close(closed) }()
	select {
	case <-closed:
	case <-input:
	case <-output:
	case <-done:
		// 子进程可能仍持有输出管道，先终止进程组再排空尾部数据。
		stop()
		select {
		case <-output:
		case <-time.After(time.Second):
		}
		return
	}
	stop()
}
