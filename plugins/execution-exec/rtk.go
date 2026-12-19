package exec

import (
	"bytes"
	"context"
	"os/exec"
)

// filterWithRTK applies the local machine's rtk pipe filter. The raw bytes are
// kept by exec's output file; a filter failure falls back to the raw chunk.
func filterWithRTK(ctx context.Context, raw []byte) (filtered []byte, ok bool) {
	path, err := exec.LookPath("rtk")
	if err != nil {
		return raw, false
	}
	cmd := exec.CommandContext(ctx, path, "pipe")
	cmd.Stdin = bytes.NewReader(raw)
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return raw, false
	}
	if out.Len() == 0 && len(raw) != 0 {
		return raw, false
	}
	return out.Bytes(), true
}
