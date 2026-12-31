// Package ws contains the Core-owned WebSocket framing adapter.
//
// The transport implementation is deliberately kept behind this package so
// resource code does not depend on a wire library directly.  Authentication,
// authorization and message semantics remain the responsibility of Core.
package ws

import (
	"context"
	"net/http"

	"github.com/coder/websocket"
)

type Conn = websocket.Conn
type DialOptions = websocket.DialOptions
type MessageType = websocket.MessageType

const (
	StatusPolicyViolation = websocket.StatusPolicyViolation
	MessageText           = websocket.MessageText
	MessageBinary         = websocket.MessageBinary
)

func Accept(w http.ResponseWriter, r *http.Request, opts *websocket.AcceptOptions) (*Conn, error) {
	return websocket.Accept(w, r, opts)
}

func Dial(ctx context.Context, url string, opts *DialOptions) (*Conn, *http.Response, error) {
	return websocket.Dial(ctx, url, opts)
}
