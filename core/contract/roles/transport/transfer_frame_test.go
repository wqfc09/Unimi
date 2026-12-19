package transport

import "testing"

func TestTransferFrameRoundTrip(t *testing.T) {
	want := TransferFrame{TransferID: "tr_demo", Kind: TransferFrameChunk, Seq: 3, Payload: []byte("payload")}
	wire, err := want.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseTransferFrame(wire)
	if err != nil {
		t.Fatal(err)
	}
	if got.TransferID != want.TransferID || got.Kind != want.Kind || got.Seq != want.Seq || string(got.Payload) != string(want.Payload) {
		t.Fatalf("got %+v", got)
	}
}

func TestTransferFrameSupportsSixteenMiBChunk(t *testing.T) {
	want := TransferFrame{TransferID: "tr_demo", Kind: TransferFrameChunk, Seq: 8, Payload: make([]byte, MaxTransferChunk)}
	wire, err := want.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseTransferFrame(wire)
	if err != nil || len(got.Payload) != MaxTransferChunk {
		t.Fatalf("16MiB chunk: frame=%d err=%v", len(got.Payload), err)
	}
}

func TestTransferFrameRejectsInvalidLengthsAndEOFPayload(t *testing.T) {
	if _, err := ParseTransferFrame([]byte{byte(TransferFrameChunk)}); err == nil {
		t.Fatal("truncated frame accepted")
	}
	if _, err := (TransferFrame{TransferID: "tr_demo", Kind: TransferFrameEOF, Payload: []byte("x")}).MarshalBinary(); err == nil {
		t.Fatal("EOF payload accepted")
	}
}

func TestTransferFrameRequiresTransferIDAndRejectsMixedIDBytes(t *testing.T) {
	if _, err := (TransferFrame{Kind: TransferFrameChunk, Seq: 1, Payload: []byte("x")}).MarshalBinary(); err == nil {
		t.Fatal("frame without transfer ID accepted")
	}
	wire, err := (TransferFrame{TransferID: "tr_demo", Kind: TransferFrameChunk, Seq: 1, Payload: []byte("x")}).MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	wire[1] = 0
	if _, err := ParseTransferFrame(wire); err == nil {
		t.Fatal("frame with missing transfer ID accepted")
	}
}
