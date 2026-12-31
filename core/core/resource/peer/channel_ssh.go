package peer

import (
	"context"
	"errors"
	"net"
	"slices"
	"time"

	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/roles/transport"
	"github.com/wqfc09/unimi/core/core/framing/ws"
)

const (
	sshFeature = "ssh-v1"
	sshMarker  = 0x53 // 与快照的 1–4 帧类型分开。
	sshChunk   = 32 << 10
)

// EnableSSH 在握手前启用。只接收指定来源，目标由本机绑定，线上不传主机或端口。
func (m *Channels) EnableSSH(accept func(context.Context, string) (net.Conn, error)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sshEnabled, m.sshAccept = true, accept
	m.refreshFeaturesLocked()
}

type sshFlow struct {
	in     chan []byte
	cancel context.CancelFunc
	next   uint64
}

func (c *Channel) writeSSH(id string, kind transport.TransferFrameKind, seq uint64, data []byte) error {
	raw, err := (transport.TransferFrame{TransferID: id, Kind: kind, Seq: seq, Payload: data}).MarshalBinary()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
	defer cancel()
	return c.conn.Write(ctx, ws.MessageBinary, append([]byte{sshMarker}, raw...))
}

// BridgeSSH 接管同用户本地套接字。节点断线即关闭该流，命令不跨连接重放。
func (c *Channel) BridgeSSH(local net.Conn) error {
	if !slices.Contains(c.session.Features, sshFeature) {
		local.Close()
		return errors.New("节点未协商 SSH")
	}
	if err := c.checkPeer(c.ctx); err != nil {
		local.Close()
		return err
	}
	id := "tr_ssh_" + string(ids.NewMessage())
	return c.startSSH(id, local)
}

func (c *Channel) startSSH(id string, local net.Conn) error {
	c.mu.Lock()
	if c.ctx.Err() != nil || c.ssh[id] != nil || len(c.ssh) >= 8 {
		c.mu.Unlock()
		if local != nil {
			local.Close()
		}
		return errors.New("节点 SSH 会话不可用")
	}
	if c.ssh == nil {
		c.ssh = make(map[string]*sshFlow)
	}
	ctx, cancel := context.WithCancel(c.ctx)
	f := &sshFlow{in: make(chan []byte, 64), cancel: cancel, next: 1}
	c.ssh[id] = f
	c.mu.Unlock()
	go func() {
		defer func() {
			cancel()
			c.mu.Lock()
			delete(c.ssh, id)
			c.mu.Unlock()
			if c.ctx.Err() == nil {
				_ = c.writeSSH(id, transport.TransferFrameEOF, 0, nil)
			}
		}()
		if local == nil {
			c.manager.mu.Lock()
			accept := c.manager.sshAccept
			c.manager.mu.Unlock()
			if accept == nil {
				return
			}
			var err error
			local, err = accept(ctx, c.session.Node)
			if err != nil {
				return
			}
		} else if c.writeSSH(id, transport.TransferFrameOffer, 0, nil) != nil {
			local.Close()
			return
		}
		defer local.Close()
		stop := context.AfterFunc(ctx, func() { local.Close() })
		defer stop()
		go func() {
			defer cancel()
			for {
				select {
				case <-ctx.Done():
					return
				case data := <-f.in:
					if data == nil {
						return
					}
					if _, err := local.Write(data); err != nil {
						return
					}
				}
			}
		}()
		buf := make([]byte, sshChunk)
		for seq := uint64(1); ; seq++ {
			n, err := local.Read(buf)
			if n > 0 && c.writeSSH(id, transport.TransferFrameChunk, seq, buf[:n]) != nil {
				return
			}
			if err != nil {
				return
			}
		}
	}()
	return nil
}

func (c *Channel) receiveSSH(data []byte) error {
	if !slices.Contains(c.session.Features, sshFeature) || len(data) > sshChunk+14+transport.MaxTransferIDLength {
		return invalidChannelMessage()
	}
	frame, err := transport.ParseTransferFrame(data)
	if err != nil {
		return invalidChannelMessage()
	}
	id := frame.TransferID
	if frame.Kind == transport.TransferFrameOffer {
		if frame.Seq != 0 || len(frame.Payload) != 0 {
			return invalidChannelMessage()
		}
		if err := c.checkPeer(c.ctx); err != nil {
			return err
		}
		if err := c.startSSH(id, nil); err != nil {
			return c.writeSSH(id, transport.TransferFrameEOF, 0, nil)
		}
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	f := c.ssh[id]
	if f == nil {
		return nil
	} // 关闭期间允许对端在途帧到达。
	if frame.Kind == transport.TransferFrameEOF {
		frame.Payload = nil
	} else if frame.Kind != transport.TransferFrameChunk || frame.Seq != f.next || len(frame.Payload) == 0 {
		f.cancel()
		return nil
	}
	f.next++
	// 慢终端只中止自身，节点读循环仍需处理工作区回执与心跳。
	select {
	case f.in <- frame.Payload:
	default:
		f.cancel()
	}
	return nil
}
