package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/contract/roles/source"
	"github.com/wqfc09/unimi/core/core/framing/httpjson"
	"github.com/wqfc09/unimi/plugins/filesystem-files"
)

func (c *clientFace) transferFile(w http.ResponseWriter, r *http.Request) {
	ctx, ok := c.workspaceOwner(w, r, op.RiskWrite)
	if !ok {
		return
	}
	var in workspaceTransferInput
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, httpjson.MaxRequestBytes))
	decoder.DisallowUnknownFields()
	media, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";")
	if strings.TrimSpace(media) != "application/json" || decoder.Decode(&in) != nil || decoder.Decode(new(any)) != io.EOF || in.IfRevision == nil || *in.IfRevision != "" || (in.Source.Node == c.node) == (in.Destination.Node == c.node) {
		httpjson.WriteTransportError(w, http.StatusBadRequest, errs.New(errs.InvalidInput, "invalid_transfer_request", "请选择本机与另一节点，在目标工作区新建文件"))
		return
	}
	stream := r.Header.Get("Accept") == "application/x-ndjson"
	if stream {
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Accel-Buffering", "no")
	}
	encoder := json.NewEncoder(w)
	finalWrite := false
	result := copyWorkspaceFile(ctx, in, func(ctx context.Context, node, workspace string, req op.Request) op.Result {
		if !stream || req.Name != "fs.transfer_write" {
			return c.workspaceCall(ctx, node, workspace, req)
		}
		// 分块只在节点间传输，客户端仅接收已获确认的字节数。
		var block struct{ Offset, Size int64 }
		if err := json.Unmarshal(req.Args, &block); err != nil {
			return op.Result{Err: errs.Normalize(err)}
		}
		finalWrite = block.Offset+files.TransferChunk >= block.Size
		result := c.workspaceCall(ctx, node, workspace, req)
		if result.Err == nil && !finalWrite {
			// 已确认的分块推进超时，避免慢速链路在正常传输途中碰到首个 HTTP 写期限。
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(65 * time.Second))
			if err := encoder.Encode(map[string]int64{"done": block.Offset + files.TransferChunk, "total": block.Size}); err != nil {
				return op.Result{Err: errs.New(errs.Cancelled, "transfer_disconnected", "客户端已断开，传输中止")}
			}
			_ = http.NewResponseController(w).Flush()
		}
		return result
	})
	if info, ok := result.Data.(source.Info); ok {
		info.Path = in.Destination.Path
		result.Data = info
	}
	if !stream {
		httpjson.WriteResult(w, result, httpjson.StatusAlwaysOK)
		return
	}
	// 只有最后一次写操作的成功回执才能证明文件已发布。
	_ = encoder.Encode(map[string]any{"result": result, "final_write": finalWrite})
}
