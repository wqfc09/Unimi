package transport

import (
	"encoding/binary"
	"errors"
)

// TransferFrameKind identifies the authenticated byte-stream frames carried
// by an already established peer Channel. The stream is separate from the
// JSON control envelope but inherits its TLS/node identity.
type TransferFrameKind byte

const (
	TransferFrameOffer TransferFrameKind = iota + 1
	TransferFrameChunk
	TransferFrameEOF
	TransferFrameAbort
)

const (
	transferFrameHeader  = 1 + 1 + 8 + 4 // kind, transfer ID length, sequence, payload length
	MaxTransferIDLength  = 128
	DefaultTransferChunk = 16 << 20
	MaxTransferChunk     = DefaultTransferChunk
)

// TransferFrame is a length-delimited binary frame. Its wire header contains
// kind, transfer_id length, sequence and payload length, followed by the
// transfer_id and payload. Offer and abort payloads are canonical JSON; chunk
// payloads are opaque provider bytes; EOF has no payload.
type TransferFrame struct {
	// TransferID binds every binary frame to the Core-issued offer. Keeping it
	// in each frame prevents a peer from accidentally mixing two concurrent
	// transfers on one WebSocket connection.
	TransferID string
	Kind       TransferFrameKind
	Seq        uint64
	Payload    []byte
}

func (f TransferFrame) MarshalBinary() ([]byte, error) {
	if !validTransferID(f.TransferID) || len(f.TransferID) > MaxTransferIDLength {
		return nil, errors.New("transfer frame requires a valid transfer_id")
	}
	if f.Kind < TransferFrameOffer || f.Kind > TransferFrameAbort {
		return nil, errors.New("invalid transfer frame kind")
	}
	if f.Kind == TransferFrameEOF && len(f.Payload) != 0 {
		return nil, errors.New("EOF frame must not contain payload")
	}
	if f.Kind == TransferFrameChunk && len(f.Payload) > MaxTransferChunk {
		return nil, errors.New("transfer chunk exceeds size limit")
	}
	if len(f.Payload) > int(^uint32(0)) {
		return nil, errors.New("transfer frame payload is too large")
	}
	out := make([]byte, transferFrameHeader+len(f.TransferID)+len(f.Payload))
	out[0] = byte(f.Kind)
	out[1] = byte(len(f.TransferID))
	binary.BigEndian.PutUint64(out[2:10], f.Seq)
	binary.BigEndian.PutUint32(out[10:14], uint32(len(f.Payload)))
	copy(out[14:14+len(f.TransferID)], f.TransferID)
	copy(out[14+len(f.TransferID):], f.Payload)
	return out, nil
}

func ParseTransferFrame(data []byte) (TransferFrame, error) {
	if len(data) < transferFrameHeader {
		return TransferFrame{}, errors.New("transfer frame header is truncated")
	}
	idLen := int(data[1])
	if idLen == 0 || idLen > MaxTransferIDLength {
		return TransferFrame{}, errors.New("invalid transfer_id length")
	}
	f := TransferFrame{Kind: TransferFrameKind(data[0]), Seq: binary.BigEndian.Uint64(data[2:10])}
	if f.Kind < TransferFrameOffer || f.Kind > TransferFrameAbort {
		return TransferFrame{}, errors.New("invalid transfer frame kind")
	}
	n := int(binary.BigEndian.Uint32(data[10:14]))
	if n != len(data)-transferFrameHeader-idLen {
		return TransferFrame{}, errors.New("transfer frame length mismatch")
	}
	f.TransferID = string(data[14 : 14+idLen])
	if !validTransferID(f.TransferID) {
		return TransferFrame{}, errors.New("invalid transfer_id")
	}
	if f.Kind == TransferFrameChunk && n > MaxTransferChunk {
		return TransferFrame{}, errors.New("transfer chunk exceeds size limit")
	}
	if f.Kind == TransferFrameEOF && n != 0 {
		return TransferFrame{}, errors.New("EOF frame must not contain payload")
	}
	f.Payload = append([]byte(nil), data[14+idLen:]...)
	return f, nil
}
