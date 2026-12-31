package app

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/contract/roles/source"
	"github.com/wqfc09/unimi/plugins/filesystem-files"
)

func TestWorkspaceTransferAcrossNodeChannel(t *testing.T) {
	address := pairingAddress(t)
	relay := newNodeEntryRelay(t, address)
	f := setupNodeEntry(t, "wss://"+relay.listener.Addr().String()+"/node", address)
	root := filepath.Join(filepath.Dir(f.a), "a-workspace")
	data := bytes.Repeat([]byte{0xff, 0, 1}, files.TransferChunk/2)
	if err := os.WriteFile(filepath.Join(root, "input.bin"), data, 0600); err != nil {
		t.Fatal(err)
	}
	rev := ""
	input := workspaceTransferInput{Source: workspaceTransferTarget{"node_entry_a", "ws_local", "input.bin"}, Destination: workspaceTransferTarget{"node_entry_b", "ws_remote", "output.bin"}, IfRevision: &rev}
	loseReceipt := false
	call := func(ctx context.Context, node, workspace string, req op.Request) op.Result {
		if node == "node_entry_a" && workspace == "ws_local" {
			return nodeEntryLocal(t, f.a, req)
		}
		if node != "node_entry_b" || workspace != "ws_remote" {
			t.Fatal("wrong target", node, workspace)
		}
		var args map[string]any
		if err := json.Unmarshal(req.Args, &args); err != nil {
			t.Fatal(err)
		}
		args["path"] = "unimi://entry-b/project/" + args["path"].(string)
		if loseReceipt && args["offset"] == float64(files.TransferChunk) {
			relay.drop.Store(true)
		}
		r, err := CallNode(ctx, f.a, node, nodeEntryRequest(req.Name, args))
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	f.allow(t, "read")
	if r := copyWorkspaceFile(t.Context(), input, call); r.Err == nil || r.Err.Code != errs.PermissionDenied {
		t.Fatal("read-only remote write", r.Err)
	}
	f.allow(t, "read", "write")
	r := copyWorkspaceFile(t.Context(), input, call)
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	if info := r.Data.(source.Info); info.Size != int64(len(data)) {
		t.Fatal(info)
	}
	if got, err := os.ReadFile(filepath.Join(f.workspace, "output.bin")); err != nil || !bytes.Equal(got, data) {
		t.Fatal("remote mismatch", err)
	}
	status := nodeEntryRemote(t, f.a, nodeEntryRequest("op.status", map[string]any{"op": r.Op}))
	if status.Data.(map[string]any)["ended_at"] == nil {
		t.Fatal("missing final receipt")
	}
	input.Source, input.Destination = input.Destination, input.Source
	input.Destination.Path = "returned.bin"
	f.allow(t, "read")
	if r := copyWorkspaceFile(t.Context(), input, call); r.Err != nil {
		t.Fatal(r.Err)
	}
	if got, err := os.ReadFile(filepath.Join(root, "returned.bin")); err != nil || !bytes.Equal(got, data) {
		t.Fatal("returned mismatch", err)
	}

	input.Source, input.Destination = input.Destination, input.Source
	input.Destination.Path = "lost.bin"
	f.allow(t, "read", "write")
	loseReceipt = true
	r = copyWorkspaceFile(t.Context(), input, call)
	if r.Err == nil || r.Err.Code != errs.UnknownOutcome || relay.dropped.Load() != 1 {
		t.Fatal("lost final receipt", r.Err)
	}
	status = nodeEntryRemote(t, f.a, nodeEntryRequest("op.status", map[string]any{"op": r.Op}))
	entry := status.Data.(map[string]any)
	if entry["ended_at"] == nil || entry["code"] != nil {
		t.Fatal("unknown outcome not reconciled", entry)
	}
	if got, err := os.ReadFile(filepath.Join(f.workspace, "lost.bin")); err != nil || !bytes.Equal(got, data) {
		t.Fatal("lost receipt mismatch", err)
	}
}
