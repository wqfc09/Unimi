package unimissh

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"

	"golang.org/x/crypto/ssh"
)

type CommandResult struct {
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	ExitCode  int    `json:"exit_code"`
	Truncated bool   `json:"truncated"`
}

const outputLimit = 256 << 10

// 超出上限后继续消耗输出，避免阻塞子进程和 SSH 窗口。
type commandOutput struct {
	dst       io.Writer
	left      int
	truncated bool
}

func (w *commandOutput) Write(p []byte) (int, error) {
	n := len(p)
	if n > w.left {
		p = p[:w.left]
		w.truncated = true
	}
	if len(p) > 0 {
		written, err := w.dst.Write(p)
		w.left -= written
		if err != nil {
			return written, err
		}
		if written != len(p) {
			return written, io.ErrShortWrite
		}
	}
	return n, nil
}

// SSH 分别复制两个输出流，合并写入时共享额度和首个写入错误。
type mergedOutput struct {
	mu sync.Mutex
	commandOutput
	conn *connection
	err  error
}

func (w *mergedOutput) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return 0, w.err
	}
	n, err := w.commandOutput.Write(p)
	if err != nil {
		w.err = err
		w.conn.Close()
	}
	return n, err
}

// Run 返回命令的退出状态，连接、授权或取消失败通过 error 返回。
func (cfg ClientConfig) Run(ctx context.Context, command string) (CommandResult, error) {
	return cfg.RunStreaming(ctx, command, nil)
}

// RunStreaming 将标准输出和错误输出串行写入 output，合计最多 256 KiB。
// output 可以为 nil，写入应及时返回。取消上下文会断开连接，由服务端终止进程组。
func (cfg ClientConfig) RunStreaming(ctx context.Context, command string, output io.Writer) (CommandResult, error) {
	conn, err := cfg.connect(ctx)
	if err != nil {
		return CommandResult{}, err
	}
	defer conn.Close()
	session, err := conn.NewSession()
	if err != nil {
		return CommandResult{}, err
	}
	defer session.Close()
	var stdout, stderr strings.Builder
	out := &commandOutput{dst: &stdout, left: outputLimit}
	errOut := &commandOutput{dst: &stderr, left: outputLimit}
	stream := &mergedOutput{commandOutput: commandOutput{dst: output, left: outputLimit}, conn: conn}
	if output != nil {
		out.dst = io.MultiWriter(&stdout, stream)
		errOut.dst = io.MultiWriter(&stderr, stream)
	}
	session.Stdout, session.Stderr = out, errOut
	err = session.Run(command)
	result := CommandResult{Stdout: stdout.String(), Stderr: stderr.String(), Truncated: out.truncated || errOut.truncated || stream.truncated}
	if stream.err != nil {
		return result, stream.err
	}
	if err != nil {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		var exit *ssh.ExitError
		if !errors.As(err, &exit) {
			return result, err
		}
		result.ExitCode = exit.ExitStatus()
	}
	return result, nil
}
