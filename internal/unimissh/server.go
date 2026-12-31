package unimissh

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

// 每个独立入口绑定一个用户、一个工作目录和一组显式权限。
type ServerConfig struct {
	User, HostKeyFile, AuthorizedKeyFile, Root string
	Shell, Exec, SFTPRead, SFTPCreate          bool
	CUAProgram                                 string
	WorkTimeout                                time.Duration
}

func (cfg ServerConfig) Serve(ctx context.Context, listener net.Listener) error {
	defer listener.Close()
	if cfg.User == "" || !filepath.IsAbs(cfg.Root) || (!cfg.Exec && !cfg.Shell && !cfg.SFTPRead && !cfg.SFTPCreate && cfg.CUAProgram == "") {
		return errors.New("user, absolute root and explicit SSH permissions required")
	}
	if cfg.WorkTimeout < 0 || cfg.WorkTimeout > MaxWorkTimeout {
		return errors.New("后台命令时限须在 0 至 24h 之间")
	}
	if cfg.WorkTimeout == 0 {
		cfg.WorkTimeout = DefaultWorkTimeout
	}
	if cfg.CUAProgram != "" {
		info, err := os.Stat(cfg.CUAProgram)
		if !filepath.IsAbs(cfg.CUAProgram) || err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
			return errors.New("CUA 需要可执行文件的绝对路径")
		}
	}
	if (cfg.Exec || cfg.Shell || cfg.CUAProgram != "") && runtime.GOOS == "windows" {
		return errors.New("当前 Windows 服务端不支持命令执行、交互终端和 CUA")
	}
	host, err := signer(cfg.HostKeyFile)
	if err != nil {
		return err
	}
	allowed, err := publicKey(cfg.AuthorizedKeyFile)
	if err != nil {
		return err
	}
	config := &ssh.ServerConfig{
		PublicKeyCallback: func(meta ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if meta.User() != cfg.User || !bytes.Equal(allowed.Marshal(), key.Marshal()) {
				return nil, errors.New("SSH access denied")
			}
			return nil, nil
		},
	}
	config.AddHostKey(host)
	root, err := os.OpenRoot(cfg.Root)
	if err != nil {
		return err
	}
	defer root.Close()
	files := fileView{root, cfg.SFTPRead, cfg.SFTPCreate}
	var cua sync.Mutex
	ctx, cancel := context.WithCancel(ctx)
	var jobs jobServer
	if cfg.Exec {
		jobs.init(ctx, cfg)
		defer jobs.Wait()
	}
	var clients sync.WaitGroup
	defer clients.Wait()
	defer cancel()
	stop := context.AfterFunc(ctx, func() { listener.Close() })
	defer stop()
	for {
		raw, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		clients.Go(func() {
			defer raw.Close()
			stop := context.AfterFunc(ctx, func() { raw.Close() })
			defer stop()
			raw.SetDeadline(time.Now().Add(handshakeTimeout))
			conn, chans, reqs, err := ssh.NewServerConn(raw, config)
			if err != nil {
				return
			}
			defer conn.Close()
			raw.SetDeadline(time.Time{})
			go ssh.DiscardRequests(reqs)
			var sessions sync.WaitGroup
			defer sessions.Wait()
			for ch := range chans {
				if ch.ChannelType() != "session" {
					ch.Reject(ssh.Prohibited, "sessions only")
					continue
				}
				sessions.Go(func() { cfg.session(ch, files, &cua, &jobs) })
			}
		})
	}
}

func (cfg ServerConfig) session(ch ssh.NewChannel, files fileView, cua *sync.Mutex, jobs *jobServer) {
	channel, requests, err := ch.Accept()
	if err != nil {
		return
	}
	defer channel.Close()
	var size struct {
		Term                      string
		Cols, Rows, Width, Height uint32
		Modes                     string
	}
	hasPTY := false
	for req := range requests {
		switch req.Type {
		case "pty-req":
			if cfg.Shell && !hasPTY && ssh.Unmarshal(req.Payload, &size) == nil && checkSize(int(size.Cols), int(size.Rows)) == nil {
				hasPTY = true
				req.Reply(true, nil)
				continue
			}
		case "exec":
			var payload struct{ Command string }
			if cfg.Exec && !hasPTY && ssh.Unmarshal(req.Payload, &payload) == nil && payload.Command != "" {
				runExec(cfg.Root, channel, req, requests, payload.Command)
				return
			}
		case "shell":
			if hasPTY && len(req.Payload) == 0 {
				runShell(cfg.Root, channel, req, requests, size.Cols, size.Rows)
				return
			}
		case "subsystem":
			var sub struct{ Name string }
			if hasPTY || ssh.Unmarshal(req.Payload, &sub) != nil {
				break
			}
			if (sub.Name == "unimi-cua" || sub.Name == cuaImages) && cfg.CUAProgram != "" && cua.TryLock() {
				defer cua.Unlock()
				runCUA(cfg.Root, cfg.CUAProgram, channel, req, requests)
				return
			}
			if sub.Name == jobSubsystem && cfg.Exec {
				if req.Reply(true, nil) == nil {
					jobs.serve(channel, requests)
				}
				return
			}
			if sub.Name == "sftp" && (files.read || files.create) {
				req.Reply(true, nil)
				go ssh.DiscardRequests(requests)
				files.serve(channel)
				return
			}
		}
		req.Reply(false, nil)
	}
}
