package unimissh

import (
	"context"
	"sync"

	"golang.org/x/crypto/ssh"
)

// Windows 服务端只提供已授权的 SFTP。
func runShell(_ string, _ ssh.Channel, start *ssh.Request, _ <-chan *ssh.Request, _, _ uint32) {
	start.Reply(false, nil)
}

func runExec(_ string, _ ssh.Channel, start *ssh.Request, _ <-chan *ssh.Request, _ string) {
	start.Reply(false, nil)
}

func runCUA(_, _ string, _ ssh.Channel, start *ssh.Request, _ <-chan *ssh.Request) {
	start.Reply(false, nil)
}

type jobServer struct{ sync.WaitGroup }

func (*jobServer) init(context.Context, ServerConfig)     {}
func (*jobServer) serve(ssh.Channel, <-chan *ssh.Request) {}
