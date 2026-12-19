package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/obs"
	"github.com/wqfc09/unimi/core/core/resource/peer"
	"github.com/wqfc09/unimi/core/core/store"
	"golang.org/x/sys/unix"
)

const (
	sshSecretPrefix  = "secret://ssh/"
	sshRefLimit      = 2048
	sshSecretTimeout = 5 * time.Second
)

type sshSecretReply struct {
	Delivered bool        `json:"delivered"`
	Error     *errs.Error `json:"error,omitempty"`
}

func sshSecretSocket(home string) string {
	return filepath.Join(home, "run", "ssh.sock")
}

func validSSHSecretRef(ref string) bool {
	return len(ref) <= sshRefLimit && strings.HasPrefix(ref, sshSecretPrefix) && pluginSecretRef.MatchString(ref)
}

func invalidSSHPipe() *errs.Error {
	return errs.New(errs.InvalidInput, "ssh_password_pipe_required", "SSH 密码只可写入明确提供的匿名管道写端")
}

// DeliverSSHPassword 把匿名管道写端交给本机密钥节点。控制连接只交换引用和状态。
func DeliverSSHPassword(ctx context.Context, home, ref string, fd int) error {
	if !supportsSSHPasswordFD {
		return errs.New(errs.Precondition, "ssh_password_platform_unsupported", "SSH 密码管道仅支持 macOS 和 Linux")
	}
	if !validSSHSecretRef(ref) {
		return errs.New(errs.InvalidInput, "ssh_password_ref_invalid", "需要精确的 secret://ssh/ 引用")
	}
	if fd < 3 || fd > math.MaxInt32 || !isAnonymousPipeWriter(fd) || sshPipeAliasesOutput(fd) {
		return invalidSSHPipe()
	}
	ctx, cancel := context.WithTimeout(ctx, sshSecretTimeout)
	defer cancel()
	connection, err := (&net.Dialer{}).DialContext(ctx, "unix", sshSecretSocket(home))
	unavailable := errs.New(errs.Unavailable, "ssh_password_delivery_unconfirmed", "本机密钥节点未确认 SSH 密码交付")
	if err != nil {
		return unavailable
	}
	conn := connection.(*net.UnixConn)
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	control := unix.UnixRights(fd)
	if _, n, err := conn.WriteMsgUnix([]byte{1}, control, nil); err != nil || n != len(control) {
		return unavailable
	}
	if _, err := io.WriteString(conn, ref); err != nil {
		return unavailable
	}
	if err := conn.CloseWrite(); err != nil {
		return unavailable
	}
	var reply sshSecretReply
	if json.NewDecoder(io.LimitReader(conn, 4096)).Decode(&reply) != nil {
		return unavailable
	}
	if reply.Error != nil {
		return reply.Error
	}
	if !reply.Delivered {
		return unavailable
	}
	return nil
}

type sshSecretDelivery struct {
	authenticator *LocalAuthenticator
	state         *store.Store
	recorder      *obs.Recorder
	reader        host.SecretReader
	node          string
	grants        []peer.SecretGrant
}

func (d sshSecretDelivery) serve(ctx context.Context, listener net.Listener) error {
	for {
		conn, err := listener.Accept()
		if err != nil {
			return err
		}
		d.handle(ctx, conn.(*net.UnixConn))
	}
}

func (d sshSecretDelivery) handle(parent context.Context, conn *net.UnixConn) {
	defer conn.Close()
	ctx, cancel := context.WithTimeout(parent, sshSecretTimeout)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	err := d.deliver(ctx, conn)
	_ = json.NewEncoder(conn).Encode(sshSecretReply{Delivered: err == nil, Error: errs.Normalize(err)})
}

func (d sshSecretDelivery) deliver(ctx context.Context, conn *net.UnixConn) error {
	fd, err := receiveSSHPasswordFD(conn)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if !isAnonymousPipeWriter(fd) {
		return invalidSSHPipe()
	}
	data, err := io.ReadAll(io.LimitReader(conn, sshRefLimit+1))
	if err != nil || !validSSHSecretRef(string(data)) {
		return errs.New(errs.InvalidInput, "ssh_password_ref_invalid", "需要精确的 secret://ssh/ 引用")
	}
	ref := string(data)
	principal, err := d.authenticator.authenticate(ctx)
	if err != nil {
		return err
	}
	ctx = authz.WithPrincipal(ctx, principal)
	id := ids.NewOp()
	const action = "secret.ssh-password"
	ctx, err = d.recorder.Begin(ctx, obs.Meta{Op: id, Node: d.node, Module: "core", Name: action, Entry: "cli", Principal: principal.ID, Client: principal.Client})
	if err != nil {
		return err
	}
	if !isLocalSecretOwner(principal) || !slices.ContainsFunc(d.grants, func(grant peer.SecretGrant) bool {
		return grant.Allows(d.node, principal.ID, ref)
	}) {
		failure := errs.New(errs.PermissionDenied, "ssh_password_access_denied", "本机身份没有该 SSH 密码的精确读取授权")
		if err := authz.Audit(ctx, d.state.DB(), id, action, op.RiskAdmin, "denied", failure.Code); err != nil {
			failure = errs.Normalize(err)
		}
		_ = d.recorder.End(ctx, failure)
		return failure
	}
	if err := authz.Audit(ctx, d.state.DB(), id, action, op.RiskAdmin, "allowed", ""); err != nil {
		_ = d.recorder.End(ctx, errs.Normalize(err))
		return err
	}
	err = d.writePassword(ctx, fd, ref)
	if endErr := d.recorder.End(ctx, errs.Normalize(err)); endErr != nil && err == nil {
		obs.Log(ctx).Warn("ssh_password_delivery_index_incomplete")
	}
	return err
}

func (d sshSecretDelivery) writePassword(ctx context.Context, fd int, ref string) error {
	value, err := d.reader.Get(ctx, ref)
	if err != nil {
		return errs.New(errs.Unavailable, "ssh_password_unavailable", "已授权的 SSH 密码当前不可用")
	}
	defer clear(value)
	// 连同换行限制在 POSIX 最小 PIPE_BUF 内，以一次原子写入交付。
	if len(value) == 0 || len(value) >= 512 || bytes.ContainsAny(value, "\r\n\x00") {
		return errs.New(errs.Precondition, "ssh_password_invalid", "SSH 密码须为短于 512 字节的非空单行值")
	}
	packet := make([]byte, len(value)+1)
	defer clear(packet)
	copy(packet, value)
	packet[len(value)] = '\n'
	if err := ctx.Err(); err != nil {
		return err
	}
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
	if err != nil || unix.SetNonblock(fd, true) != nil {
		return invalidSSHPipe()
	}
	defer unix.FcntlInt(uintptr(fd), unix.F_SETFL, flags)
	if n, err := unix.Write(fd, packet); err != nil || n != len(packet) {
		return errs.New(errs.Unavailable, "ssh_password_pipe_write_failed", "匿名管道无法接收完整的 SSH 密码")
	}
	return nil
}

func receiveSSHPasswordFD(conn *net.UnixConn) (int, error) {
	data := make([]byte, 1)
	control := make([]byte, unix.CmsgSpace(4))
	n, length, flags, _, err := conn.ReadMsgUnix(data, control)
	messages, controlErr := unix.ParseSocketControlMessage(control[:length])
	var received []int
	for _, message := range messages {
		fds, err := unix.ParseUnixRights(&message)
		if err != nil {
			controlErr = err
			continue
		}
		received = append(received, fds...)
	}
	if err != nil || controlErr != nil || n != 1 || data[0] != 1 || flags&(unix.MSG_TRUNC|unix.MSG_CTRUNC) != 0 || len(received) != 1 {
		for _, fd := range received {
			_ = unix.Close(fd)
		}
		return -1, invalidSSHPipe()
	}
	unix.CloseOnExec(received[0])
	return received[0], nil
}

func isAnonymousPipeWriter(fd int) bool {
	var status unix.Stat_t
	if fd < 0 || unix.Fstat(fd, &status) != nil || status.Mode&unix.S_IFMT != unix.S_IFIFO || !isAnonymousSSHPipe(fd, status) {
		return false
	}
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
	return err == nil && flags&unix.O_ACCMODE == unix.O_WRONLY
}

func sshPipeAliasesOutput(fd int) bool {
	var pipe, output unix.Stat_t
	if unix.Fstat(fd, &pipe) != nil {
		return true
	}
	for _, stream := range []int{1, 2} {
		if unix.Fstat(stream, &output) == nil && output.Mode&unix.S_IFMT == unix.S_IFIFO && output.Dev == pipe.Dev && output.Ino == pipe.Ino {
			return true
		}
	}
	return false
}
