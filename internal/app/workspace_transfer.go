package app

import (
	"context"
	"encoding/json"
	"io/fs"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/plugins/filesystem-files"
)

type workspaceTransferTarget struct {
	Node      string `json:"node"`
	Workspace string `json:"workspace"`
	Path      string `json:"path"`
}

type workspaceTransferInput struct {
	Source      workspaceTransferTarget `json:"source"`
	Destination workspaceTransferTarget `json:"destination"`
	IfRevision  *string                 `json:"if_revision"`
}

// 每次分块都重新经过两侧的操作授权。仅向浏览器返回最终目标元数据或失败操作号。
func copyWorkspaceFile(ctx context.Context, input workspaceTransferInput, call func(context.Context, string, string, op.Request) op.Result) op.Result {
	src, dst := input.Source, input.Destination
	if src.Node == dst.Node || input.IfRevision == nil {
		return op.Result{Err: errs.New(errs.InvalidInput, "invalid_transfer_target", "须指定不同节点和目标文件版本")}
	}
	for _, target := range []workspaceTransferTarget{src, dst} {
		if target.Node == "" || target.Workspace == "" || !fs.ValidPath(target.Path) || target.Path == "." {
			return op.Result{Err: errs.New(errs.InvalidInput, "invalid_transfer_target", "传输两端须指定节点、工作区和相对文件路径")}
		}
	}
	read := files.TransferReadInput{Path: src.Path}
	write := files.TransferWriteInput{Path: dst.Path, IfRevision: *input.IfRevision}
	for {
		raw, err := json.Marshal(read)
		if err != nil {
			return op.Result{Err: errs.Normalize(err)}
		}
		r := call(ctx, src.Node, src.Workspace, op.Request{Name: "fs.transfer_read", Args: raw})
		if r.Err != nil {
			r.Data = nil
			return r
		}
		var block files.TransferBlock
		if !decodeWorkspaceData(r.Data, &block) || block.Revision == "" || block.Size < 0 || block.Size > files.TransferLimit || (read.Offset > 0 && (block.Revision != read.Revision || block.Size != write.Size)) {
			return op.Result{Op: r.Op, Err: errs.New(errs.Precondition, "invalid_transfer_source", "源文件版本、大小或分块回执无效")}
		}
		write.Data, write.Size = block.Data, block.Size
		raw, err = json.Marshal(write)
		if err != nil {
			return op.Result{Err: errs.Normalize(err)}
		}
		r = call(ctx, dst.Node, dst.Workspace, op.Request{Name: "fs.transfer_write", Args: raw})
		if r.Err != nil {
			r.Data = nil
			return r
		}
		var receipt files.TransferReceipt
		next := read.Offset + files.TransferChunk
		if decodeWorkspaceData(r.Data, &receipt) {
			if next >= write.Size && receipt.Info != nil && receipt.Info.Size == write.Size && receipt.Info.Revision != "" {
				r.Data = *receipt.Info
				return r
			}
			if next < write.Size && receipt.Info == nil && receipt.Session != "" {
				read.Offset, read.Revision = next, block.Revision
				write.Offset, write.Session = next, receipt.Session
				continue
			}
		}
		failure := errs.New(errs.UnknownOutcome, "invalid_transfer_receipt", "无法确认接收结果，请按原操作号核对")
		failure.Op = r.Op
		failure.SideEffect = errs.SideEffectPossible
		return op.Result{Op: r.Op, Err: failure}
	}
}

// 本机结果是插件结构体，节点通道解码后为 JSON 对象。
func decodeWorkspaceData[T any](data any, out *T) bool {
	if v, ok := data.(T); ok {
		*out = v
		return true
	}
	raw, err := json.Marshal(data)
	return err == nil && json.Unmarshal(raw, out) == nil
}
