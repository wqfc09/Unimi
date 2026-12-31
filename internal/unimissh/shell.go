//go:build !windows

package unimissh

import (
	"io"
	"os"
	"os/exec"
	"os/user"
	"time"

	"github.com/creack/pty"
	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/unix"
)

// 沿用 Atelier 的非阻塞 PTY 做法，让 Close 可以中断正在等待的读写。
func pollableTerminal(master *os.File) (*os.File, error) {
	defer master.Close()
	fd, err := unix.FcntlInt(master.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	if err := unix.SetNonblock(fd, true); err != nil {
		unix.Close(fd)
		return nil, err
	}
	return os.NewFile(uintptr(fd), master.Name()), nil
}

func stopShell(tty *os.File, shell *os.Process) {
	// PTY 为 shell 建立独立会话。只向该会话内的前台组和 shell 组发信号。
	foreground, err := unix.IoctlGetInt(int(tty.Fd()), unix.TIOCGPGRP)
	if err == nil && foreground > 1 && foreground != shell.Pid {
		if sid, err := unix.Getsid(foreground); err == nil && sid == shell.Pid {
			unix.Kill(-foreground, unix.SIGKILL)
		}
	}
	if sid, err := unix.Getsid(shell.Pid); err == nil && sid == shell.Pid && sid > 1 {
		unix.Kill(-sid, unix.SIGKILL)
	}
	shell.Kill()
}

func runShell(dir string, ch ssh.Channel, start *ssh.Request, requests <-chan *ssh.Request, cols, rows uint32) {
	account, err := user.Current()
	if err != nil {
		start.Reply(false, nil)
		return
	}
	// 工作区仅是起始目录。进程继承服务账号的系统权限，环境变量按白名单传入。
	cmd := exec.Command("/bin/sh", "-i")
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin",
		"HOME=" + account.HomeDir, "USER=" + account.Username, "LOGNAME=" + account.Username,
		"LANG=C.UTF-8", "TERM=xterm-256color", "PWD=" + dir, "HISTFILE=/dev/null",
	}
	master, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: uint16(cols), Rows: uint16(rows)})
	if err != nil {
		start.Reply(false, nil)
		return
	}
	tty, err := pollableTerminal(master)
	if err != nil {
		cmd.Process.Kill()
		cmd.Wait()
		start.Reply(false, nil)
		return
	}
	defer tty.Close()
	start.Reply(true, nil)
	go io.Copy(tty, ch)
	output := make(chan struct{})
	go func() {
		io.Copy(ch, tty)
		close(output)
	}()
	done := make(chan struct{})
	go func() { cmd.Wait(); close(done) }()
	for {
		select {
		case req, ok := <-requests:
			if !ok {
				stopShell(tty, cmd.Process)
				<-done
				return
			}
			var size struct{ Cols, Rows, Width, Height uint32 }
			valid := req.Type == "window-change" && ssh.Unmarshal(req.Payload, &size) == nil && checkSize(int(size.Cols), int(size.Rows)) == nil
			req.Reply(valid && pty.Setsize(tty, &pty.Winsize{Cols: uint16(size.Cols), Rows: uint16(size.Rows)}) == nil, nil)
		case <-done:
			// 正常退出尽量发送尾部输出，客户端停止读取时也能结束会话。
			select {
			case <-output:
			case <-time.After(time.Second):
			}
			ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Code uint32 }{uint32(cmd.ProcessState.ExitCode())}))
			return
		}
	}
}
