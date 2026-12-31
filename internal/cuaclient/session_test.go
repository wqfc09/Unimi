package cuaclient

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"net"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestSession(t *testing.T) {
	var screenshot bytes.Buffer
	if err := png.Encode(&screenshot, image.NewRGBA(image.Rect(0, 0, 2, 3))); err != nil {
		t.Fatal(err)
	}
	local, peer := net.Pipe()
	deadline := time.Now().Add(5 * time.Second)
	peer.SetDeadline(deadline)
	ctx, cancel := context.WithDeadline(t.Context(), deadline)
	defer cancel()
	done := make(chan struct{})
	defer func() {
		local.Close()
		<-done
	}()
	go func() {
		defer close(done)
		defer peer.Close()
		in, out := json.NewDecoder(peer), json.NewEncoder(peer)
		for {
			var frame struct {
				ID     any
				Method string
				Params json.RawMessage
			}
			if err := in.Decode(&frame); err != nil {
				if err != io.EOF {
					t.Error(err)
				}
				return
			}
			var result any
			switch frame.Method {
			case "initialize":
				var p mcp.InitializeParams
				if err := json.Unmarshal(frame.Params, &p); err != nil || p.ProtocolVersion != "2025-11-25" || p.Capabilities.Elicitation == nil || p.Capabilities.Elicitation.Form == nil {
					t.Errorf("unexpected initialize: %s", frame.Params)
					return
				}
				result = json.RawMessage(`{"protocolVersion":"2025-11-25","serverInfo":{"name":"dsh_cua","version":"1"},"capabilities":{"tools":{}}}`)
			case "notifications/initialized":
				continue
			case "tools/list":
				result = json.RawMessage(`{"tools":[{"name":"cua_reset","inputSchema":{"type":"object"}},{"name":"cua_run_code","inputSchema":{"type":"object"}},{"name":"cua_get_api_reference","inputSchema":{"type":"object"}}]}`)
			case "tools/call":
				if err := out.Encode(json.RawMessage(`{"jsonrpc":"2.0","id":90,"method":"elicitation/create","params":{"mode":"form","message":"Allow?","requestedSchema":{"type":"object","properties":{}}}}`)); err != nil {
					t.Error(err)
					return
				}
				var answer struct{ Result mcp.ElicitResult }
				if err := in.Decode(&answer); err != nil || answer.Result.Action != "cancel" {
					t.Errorf("elicitation: %v, %v", answer, err)
					return
				}
				result = &mcp.CallToolResult{IsError: true, Content: []mcp.Content{
					&mcp.TextContent{Text: "denied"}, &mcp.ImageContent{MIMEType: "image/png", Data: screenshot.Bytes()},
				}}
			default:
				t.Errorf("unexpected request %q", frame.Method)
				return
			}
			if err := out.Encode(map[string]any{"jsonrpc": "2.0", "id": frame.ID, "result": result}); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	s, err := Open(ctx, local)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Call(ctx, "unknown", nil); err == nil {
		t.Error("unknown tool accepted")
	}
	r, err := s.Call(ctx, "cua_run_code", map[string]any{"code": "inspect(42)", "description": "test"})
	if err != nil || !r.IsError || r.Text != "denied" || len(r.Images) != 1 || r.Images[0].MIMEType != "image/png" || r.Images[0].Width != 2 || r.Images[0].Height != 3 || r.Images[0].SizeBytes != screenshot.Len() {
		t.Fatalf("unexpected result: images=%d, error=%v", len(r.Images), err)
	}
	if err := s.Close(); err != nil {
		t.Error(err)
	}
	<-done
}

func TestImageLimits(t *testing.T) {
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 1, 1)), nil); err != nil {
		t.Fatal(err)
	}
	jpeg := &mcp.ImageContent{MIMEType: "image/jpeg", Data: make([]byte, 2<<20)}
	copy(jpeg.Data, buf.Bytes())
	if _, err := project(&mcp.CallToolResult{Content: []mcp.Content{jpeg, jpeg}}); err != nil {
		t.Fatal(err)
	}
	for _, blocks := range [][]mcp.Content{
		{jpeg, jpeg, jpeg},
		{&mcp.ImageContent{MIMEType: "image/jpeg", Data: buf.Bytes()[:buf.Len()-10]}},
		{&mcp.ImageContent{MIMEType: "image/jpeg", Data: append(jpeg.Data, 0)}},
		{&mcp.ImageContent{MIMEType: "image/png", Data: jpeg.Data}},
	} {
		if _, err := project(&mcp.CallToolResult{Content: blocks}); err == nil {
			t.Error("invalid image accepted")
		}
	}
}
