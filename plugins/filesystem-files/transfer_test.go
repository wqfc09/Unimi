package files

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
)

func TestTransferInterruptedAndChangedTarget(t *testing.T) {
	m, root := testModule(t)
	caller := host.CallerInfo{Principal: "owner"}
	in := TransferWriteInput{Path: "out.bin", Size: TransferChunk + 1, Data: base64.StdEncoding.EncodeToString(make([]byte, TransferChunk))}
	receipt, err := m.receiveBlock(t.Context(), caller, in)
	if err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) > 0 {
		t.Fatal("partial file visible", entries, err)
	}
	in.Session, in.Offset, in.Data = receipt.Session, TransferChunk, "/w=="
	_, err = m.receiveBlock(t.Context(), host.CallerInfo{Principal: "other"}, in)
	requireCode(t, err, errs.Conflict)
	path := filepath.Join(root, "out.bin")
	if err := os.WriteFile(path, []byte("concurrent"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = m.receiveBlock(t.Context(), caller, in)
	requireCode(t, err, errs.Conflict)
	if data, err := os.ReadFile(path); err != nil || string(data) != "concurrent" || m.incoming != nil {
		t.Fatal("conflicting update lost or staging retained", err)
	}
}

func TestTransferLimitAndSourceRevision(t *testing.T) {
	m, root := testModule(t)
	path := filepath.Join(root, "in.bin")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, TransferLimit+1); err != nil {
		t.Fatal(err)
	}
	in := TransferReadInput{Path: "in.bin"}
	_, err := m.handleTransferRead(t.Context(), in, nil)
	requireCode(t, err, errs.Precondition)
	if err := os.Truncate(path, TransferLimit); err != nil {
		t.Fatal(err)
	}
	first, err := m.handleTransferRead(t.Context(), in, nil)
	if err != nil {
		t.Fatal(err)
	}
	in.Offset, in.Revision = TransferChunk, first.(TransferBlock).Revision
	if err := os.Truncate(path, TransferLimit-1); err != nil {
		t.Fatal(err)
	}
	_, err = m.handleTransferRead(t.Context(), in, nil)
	requireCode(t, err, errs.Conflict)
}
