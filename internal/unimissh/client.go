package unimissh

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

const handshakeTimeout = 10 * time.Second

type ClientConfig struct {
	Address, User, IdentityFile, HostPublicKeyFile string
}

func signer(path string) (ssh.Signer, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ssh.ParsePrivateKey(data)
}

func publicKey(path string) (ssh.PublicKey, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	key, _, options, rest, err := ssh.ParseAuthorizedKey(data)
	if err != nil || len(options) != 0 || len(rest) != 0 {
		return nil, errors.New("expected one SSH public key without options")
	}
	return key, nil
}

type connection struct {
	*ssh.Client
	stop func() bool
}

func (c *connection) Close() error {
	c.stop()
	return c.Client.Close()
}

func (cfg ClientConfig) connect(ctx context.Context) (*connection, error) {
	if cfg.User == "" || cfg.Address == "" {
		return nil, errors.New("SSH target and user required")
	}
	key, err := signer(cfg.IdentityFile)
	if err != nil {
		return nil, err
	}
	host, err := publicKey(cfg.HostPublicKeyFile)
	if err != nil {
		return nil, err
	}
	dialer := net.Dialer{Timeout: handshakeTimeout}
	network, address := "tcp", cfg.Address
	if path, ok := strings.CutPrefix(address, "unix:"); ok {
		if !filepath.IsAbs(path) {
			return nil, errors.New("本机套接字需要绝对路径")
		}
		network, address = "unix", path
	}
	raw, err := dialer.DialContext(ctx, network, address)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { raw.Close() })
	raw.SetDeadline(time.Now().Add(handshakeTimeout))
	conn, chans, reqs, err := ssh.NewClientConn(raw, cfg.Address, &ssh.ClientConfig{
		User: cfg.User, Auth: []ssh.AuthMethod{ssh.PublicKeys(key)}, HostKeyCallback: ssh.FixedHostKey(host),
	})
	if err != nil {
		stop()
		raw.Close()
		return nil, err
	}
	raw.SetDeadline(time.Time{})
	return &connection{ssh.NewClient(conn, chans, reqs), stop}, nil
}

type Terminal struct {
	io.Reader
	io.Writer
	session *ssh.Session
	conn    *connection
}

func (t *Terminal) Close() error { return t.conn.Close() }

func checkSize(cols, rows int) error {
	if cols < 1 || rows < 1 || cols > 65535 || rows > 65535 {
		return errors.New("invalid terminal size")
	}
	return nil
}

func (t *Terminal) Resize(cols, rows int) error {
	if err := checkSize(cols, rows); err != nil {
		return err
	}
	return t.session.WindowChange(rows, cols)
}

func (cfg ClientConfig) OpenTerminal(ctx context.Context, cols, rows int) (*Terminal, error) {
	if err := checkSize(cols, rows); err != nil {
		return nil, err
	}
	conn, err := cfg.connect(ctx)
	if err != nil {
		return nil, err
	}
	session, err := conn.NewSession()
	if err != nil {
		conn.Close()
		return nil, err
	}
	t := &Terminal{session: session, conn: conn}
	t.Reader, err = session.StdoutPipe()
	if err == nil {
		t.Writer, err = session.StdinPipe()
	}
	if err == nil {
		err = session.RequestPty("xterm-256color", rows, cols, nil)
	}
	if err == nil {
		err = session.Shell()
	}
	if err != nil {
		conn.Close()
		return nil, err
	}
	return t, nil
}

type SFTP struct {
	*sftp.Client
	conn *connection
}

func (s *SFTP) Close() error {
	defer s.conn.Close()
	return s.Client.Close()
}

func (cfg ClientConfig) OpenSFTP(ctx context.Context) (*SFTP, error) {
	conn, err := cfg.connect(ctx)
	if err != nil {
		return nil, err
	}
	client, err := sftp.NewClient(conn.Client)
	if err != nil {
		conn.Close()
		return nil, err
	}
	return &SFTP{client, conn}, nil
}

// OpenSFTPStream 把已核对主机公钥的 SFTP 子系统交给外部协议客户端。
func (cfg ClientConfig) OpenSFTPStream(ctx context.Context) (io.ReadWriteCloser, error) {
	return cfg.openSubsystem(ctx, "sftp")
}

// OpenCUA 在独立连接上打开桌面协议流。取消上下文或关闭流会断开连接。
func (cfg ClientConfig) OpenCUA(ctx context.Context) (io.ReadWriteCloser, error) {
	return cfg.openSubsystem(ctx, "unimi-cua")
}

const cuaImages = "unimi-cua-images"

// OpenCUAImages 使用按调用选择截图格式的 MCP 行协议，和原始流共用桌面租约。
func (cfg ClientConfig) OpenCUAImages(ctx context.Context) (io.ReadWriteCloser, error) {
	return cfg.openSubsystem(ctx, cuaImages)
}

func (cfg ClientConfig) openSubsystem(ctx context.Context, name string) (io.ReadWriteCloser, error) {
	conn, err := cfg.connect(ctx)
	if err != nil {
		return nil, err
	}
	session, err := conn.NewSession()
	if err != nil {
		conn.Close()
		return nil, err
	}
	stream := struct {
		io.Reader
		io.Writer
		io.Closer
	}{Closer: conn}
	stream.Reader, err = session.StdoutPipe()
	if err == nil {
		stream.Writer, err = session.StdinPipe()
	}
	if err == nil {
		if err = session.RequestSubsystem(name); err != nil {
			err = fmt.Errorf("SSH 子系统 %s 不可用或未授权: %w", name, err)
		}
	}
	if err != nil {
		conn.Close()
		return nil, err
	}
	return stream, nil
}
