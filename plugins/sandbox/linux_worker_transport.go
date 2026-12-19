package sandbox

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"
)

// sendLinuxWorkerSetup 只通过匿名管道传递一次启动参数；返回前收回本次 writer。
func sendLinuxWorkerSetup(cmd *exec.Cmd, procs *os.File, payload []byte) error {
	input, output, err := os.Pipe()
	if err != nil {
		return err
	}
	defer input.Close()
	defer output.Close()
	ready, signal, err := os.Pipe()
	if err != nil {
		return err
	}
	defer ready.Close()
	defer signal.Close()
	cmd.ExtraFiles = []*os.File{input, procs, signal}
	if err := cmd.Start(); err != nil {
		return err
	}
	_ = input.Close()
	_ = signal.Close()
	written := make(chan error, 1)
	go func() {
		_, writeErr := output.Write(payload)
		_ = output.Close()
		written <- writeErr
	}()
	_ = ready.SetReadDeadline(time.Now().Add(3 * time.Second))
	var ack [1]byte
	_, ackErr := io.ReadFull(ready, ack[:])
	// 关闭可中断正在等待管道空间的 Write，随后收回 writer；失败路径也不留下后台写入。
	_ = output.Close()
	writeErr := <-written
	if ackErr != nil || ack[0] != 1 || writeErr != nil {
		// 只回收本次尚未确认入组的直属可信 trampoline；整树结果仍由 cgroup 对账。
		_ = cmd.Process.Kill()
		go func() { _ = cmd.Wait() }()
		return fmt.Errorf("worker setup or membership acknowledgement failed")
	}
	return nil
}
