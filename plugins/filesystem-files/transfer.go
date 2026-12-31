package files

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"io"
	"os"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/roles/source"
)

// 整文件限制按原始字节计。分块经 Base64 后仍要留出节点信封空间。
const (
	TransferLimit = 64 << 20
	TransferChunk = 256 << 10
)

type TransferReadInput struct {
	Workspace string `json:"workspace,omitempty" doc:"指定已登记工作区时，路径相对于该根"`
	Path      string `json:"path" min:"1"`
	Offset    int64  `json:"offset" min:"0"`
	Revision  string `json:"revision"`
}

type TransferBlock struct {
	Revision string `json:"revision"`
	Size     int64  `json:"size"`
	Data     string `json:"data"`
}

type TransferWriteInput struct {
	Workspace  string `json:"workspace,omitempty" doc:"指定已登记工作区时，路径相对于该根"`
	Path       string `json:"path" min:"1"`
	IfRevision string `json:"if_revision"`
	Session    string `json:"session"`
	Offset     int64  `json:"offset" min:"0"`
	Size       int64  `json:"size" min:"0"`
	Data       string `json:"data"`
}

type TransferReceipt struct {
	Session string       `json:"session,omitempty"`
	Info    *source.Info `json:"info,omitempty"`
}

func (m *Module) handleTransferRead(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
	in := args.(TransferReadInput)
	file, info, err := m.openFile(ctx, in.Path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	if info.Size > TransferLimit {
		return nil, errs.New(errs.Precondition, "transfer_too_large", "单文件传输上限为 64 MiB")
	}
	if in.Offset < 0 || in.Offset > info.Size || (in.Offset != 0 && in.Offset == info.Size) {
		return nil, errs.New(errs.InvalidInput, "invalid_offset", "读取偏移超出文件范围")
	}
	if (in.Offset > 0 || in.Revision != "") && in.Revision != info.Revision {
		return nil, conflict()
	}
	data := make([]byte, min(TransferChunk, info.Size-in.Offset))
	if _, err := file.ReadAt(data, in.Offset); err != nil {
		return nil, fileError(ctx, err, errs.SideEffectNone)
	}
	after, err := file.Stat()
	if err != nil {
		return nil, fileError(ctx, err, errs.SideEffectNone)
	}
	if metadataRevision(after) != info.Revision {
		return nil, conflict()
	}
	return TransferBlock{Revision: info.Revision, Size: info.Size, Data: base64.StdEncoding.EncodeToString(data)}, nil
}

// 每个根同时暂存一份文件。writeMu 保护会话和最终替换，分块之间释放锁。
type incomingTransfer struct {
	caller                  host.CallerInfo
	path, revision, session string
	size, offset            int64
	file                    *os.File
	timer                   *time.Timer
}

func (m *Module) discardTransfer() {
	if t := m.incoming; t != nil {
		if t.timer != nil {
			t.timer.Stop()
		}
		_ = t.file.Close()
		_ = os.Remove(t.file.Name())
		m.incoming = nil
	}
}

func (m *Module) receiveBlock(ctx context.Context, caller host.CallerInfo, in TransferWriteInput) (TransferReceipt, error) {
	var empty TransferReceipt
	relative, err := m.normalizePath(in.Path)
	if err != nil {
		return empty, err
	}
	if in.Size < 0 || in.Size > TransferLimit || in.Offset < 0 || in.Offset > in.Size || (in.Offset != 0 && in.Offset == in.Size) || len(in.Data) > base64.StdEncoding.EncodedLen(TransferChunk) {
		return empty, errs.New(errs.InvalidInput, "invalid_transfer_size", "文件大小或传输偏移无效")
	}
	data, err := base64.StdEncoding.DecodeString(in.Data)
	if err != nil || int64(len(data)) != min(TransferChunk, in.Size-in.Offset) {
		return empty, errs.New(errs.InvalidInput, "invalid_transfer_block", "二进制分块格式或长度无效")
	}
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	if err := contextError(ctx); err != nil {
		return empty, err
	}
	t := m.incoming
	if in.Offset == 0 && in.Session == "" {
		if t != nil {
			return empty, errs.New(errs.Conflict, "transfer_busy", "已有文件正在接收")
		}
		if _, _, err := m.checkWriteRevision(ctx, relative, in.IfRevision); err != nil {
			return empty, err
		}
		f, err := os.CreateTemp("", "unimi-transfer-*")
		if err != nil {
			return empty, fileError(ctx, err, errs.SideEffectNone)
		}
		t = &incomingTransfer{caller: caller, path: relative, revision: in.IfRevision, session: rand.Text(), size: in.Size, file: f}
		m.incoming = t
	} else if t == nil || caller != t.caller || in.Session != t.session || in.Offset != t.offset || relative != t.path || in.IfRevision != t.revision || in.Size != t.size {
		return empty, errs.New(errs.Conflict, "transfer_mismatch", "传输会话、目标或偏移不匹配")
	}
	if _, err := t.file.Write(data); err != nil {
		m.discardTransfer()
		return empty, fileError(ctx, err, errs.SideEffectNone)
	}
	t.offset += int64(len(data))
	if t.offset < t.size {
		if t.timer != nil {
			t.timer.Stop()
		}
		offset := t.offset
		t.timer = time.AfterFunc(time.Minute, func() {
			m.writeMu.Lock()
			defer m.writeMu.Unlock()
			if m.incoming == t && t.offset == offset {
				m.discardTransfer()
			}
		})
		return TransferReceipt{Session: t.session}, nil
	}
	defer m.discardTransfer()
	current, exists, err := m.checkWriteRevision(ctx, relative, in.IfRevision)
	if err != nil {
		return empty, err
	}
	info, err := m.commitWrite(ctx, relative, io.NewSectionReader(t.file, 0, t.size), t.size, in.IfRevision, current, exists)
	if err != nil {
		return empty, err
	}
	return TransferReceipt{Info: &info}, nil
}
