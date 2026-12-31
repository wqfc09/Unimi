//go:build !windows

package unimissh

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"sync/atomic"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/wqfc09/unimi/internal/cuaimage"
)

// 桌面会话只允许一个在途调用。按请求 ID 匹配，避免误改授权请求和进度通知。
type imageRelay struct{ jpegID atomic.Value }

func (r *imageRelay) copyFrames(dst io.Writer, src io.Reader, requests bool) {
	lines := bufio.NewScanner(src)
	lines.Buffer(nil, 24<<20)
	for lines.Scan() {
		line := lines.Bytes()
		var frame struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Meta struct {
					JPEG bool `json:"unimi/jpeg"`
				} `json:"_meta"`
			} `json:"params"`
		}
		if json.Unmarshal(line, &frame) != nil {
			return
		}
		if requests && frame.Method == "tools/call" {
			id := ""
			if frame.Params.Meta.JPEG {
				id = string(frame.ID)
			}
			r.jpegID.Store(id)
		}
		if !requests && frame.Method == "" && len(frame.ID) != 0 && r.jpegID.Load() == string(frame.ID) {
			var err error
			line, err = jpegResponse(line)
			if err != nil {
				return
			}
		}
		if _, err := dst.Write(append(line, '\n')); err != nil {
			return
		}
	}
}

func jpegResponse(line []byte) ([]byte, error) {
	var response struct {
		JSONRPC string              `json:"jsonrpc"`
		ID      json.RawMessage     `json:"id"`
		Result  *mcp.CallToolResult `json:"result"`
	}
	if err := json.Unmarshal(line, &response); err != nil {
		return nil, err
	}
	if response.Result == nil {
		return line, nil
	}
	count := 0
	for _, block := range response.Result.Content {
		img, ok := block.(*mcp.ImageContent)
		if !ok {
			continue
		}
		count++
		if count > 2 {
			return nil, errors.New("too many screenshots")
		}
		data, err := cuaimage.JPEG(img.Data, img.MIMEType)
		if err != nil {
			return nil, err
		}
		img.Data, img.MIMEType = data, "image/jpeg"
	}
	if count == 0 {
		return line, nil
	}
	return json.Marshal(response)
}
