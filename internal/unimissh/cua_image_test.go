//go:build !windows

package unimissh

import (
	"bytes"
	"encoding/json"
	"image"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"testing"
)

func TestCUAImageSubsystem(t *testing.T) {
	dir := t.TempDir()
	var pngData bytes.Buffer
	if err := png.Encode(&pngData, image.NewRGBA(image.Rect(0, 0, 2000, 1000))); err != nil {
		t.Fatal(err)
	}
	frame, err := json.Marshal(map[string]any{"type": "image", "mimeType": "image/png", "data": pngData.Bytes()})
	if err != nil {
		t.Fatal(err)
	}
	program := filepath.Join(dir, "fake-dsh")
	script := `#!/bin/sh
while read -r id; do
  echo '{"jsonrpc":"2.0","method":"notifications/message","params":{}}'
  echo '{"jsonrpc":"2.0","id":7,"result":{"content":[` + string(frame) + `]}}'
done
`
	if err := os.WriteFile(program, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	client, ctx, stop := loopback(t, ServerConfig{Root: dir, CUAProgram: program})
	defer stop()
	stream, err := client.OpenCUAImages(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	if _, err := client.OpenCUA(ctx); err == nil {
		t.Fatal("desktop lock was bypassed")
	}
	in, out := json.NewDecoder(stream), json.NewEncoder(stream)
	for _, compress := range []bool{true, false} {
		req := map[string]any{"jsonrpc": "2.0", "method": "tools/call", "id": 7, "params": map[string]any{"_meta": map[string]bool{"unimi/jpeg": compress}}}
		if err := out.Encode(req); err != nil {
			t.Fatal(err)
		}
		var notification struct{ Method string }
		if err := in.Decode(&notification); err != nil || notification.Method != "notifications/message" {
			t.Fatal("missing notification", err)
		}
		var response struct {
			Result struct {
				Content []struct {
					Data     []byte
					MIMEType string
				}
			}
		}
		if err := in.Decode(&response); err != nil || len(response.Result.Content) != 1 {
			t.Fatal("missing screenshot", err)
		}
		img := response.Result.Content[0]
		if !compress {
			if img.MIMEType != "image/png" || !bytes.Equal(img.Data, pngData.Bytes()) {
				t.Fatal("original screenshot changed")
			}
			continue
		}
		got, err := jpeg.Decode(bytes.NewReader(img.Data))
		if err != nil || img.MIMEType != "image/jpeg" || got.Bounds().Dx() != 1600 || got.Bounds().Dy() != 800 {
			t.Fatal("invalid JPEG", err)
		}
	}
}
