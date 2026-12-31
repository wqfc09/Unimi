// Package cuaclient 连接目标机上的独立 DSH CUA 服务。
package cuaclient

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/wqfc09/unimi/internal/cuaimage"
)

const protocol = "2025-11-25"

var toolNames = []string{"cua_get_api_reference", "cua_reset", "cua_run_code"}

type Session struct {
	client *mcp.ClientSession
}

type Image struct {
	Data []byte `json:"data"`
	cuaimage.Info
}

type Result struct {
	Text    string  `json:"text"`
	Images  []Image `json:"images,omitempty"`
	IsError bool    `json:"is_error"`
}

// SDK 分别关闭读端和写端，共享流由读端关闭一次。
type sharedWriter struct{ io.Writer }

func (sharedWriter) Close() error { return nil }

// Open 接管双向流，握手失败时也会关闭它。
func Open(ctx context.Context, stream io.ReadWriteCloser) (*Session, error) {
	client := mcp.NewClient(&mcp.Implementation{Name: "unimi", Version: "0.1"}, &mcp.ClientOptions{
		// 桌面许可由目标机本地确认，拒绝代答转发来的表单。
		ElicitationHandler: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			return &mcp.ElicitResult{Action: "cancel"}, nil
		},
	})
	cs, err := client.Connect(ctx, &mcp.IOTransport{Reader: stream, Writer: sharedWriter{stream}}, &mcp.ClientSessionOptions{ProtocolVersion: protocol})
	if err != nil {
		return nil, fmt.Errorf("initialize DSH CUA: %w", err)
	}
	init := cs.InitializeResult()
	if init.ProtocolVersion != protocol || init.ServerInfo == nil || init.ServerInfo.Name != "dsh_cua" {
		_ = cs.Close()
		return nil, fmt.Errorf("expected dsh_cua with protocol %s", protocol)
	}
	var names []string
	for tool, err := range cs.Tools(ctx, nil) {
		if err != nil {
			_ = cs.Close()
			return nil, fmt.Errorf("list DSH CUA tools: %w", err)
		}
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	if !slices.Equal(names, toolNames) {
		_ = cs.Close()
		return nil, fmt.Errorf("unexpected DSH CUA tools: %q", names)
	}
	return &Session{client: cs}, nil
}

func (s *Session) Close() error { return s.client.Close() }

func (s *Session) Call(ctx context.Context, name string, args map[string]any) (Result, error) {
	return s.call(ctx, name, args, nil)
}

func (s *Session) RunJPEG(ctx context.Context, args map[string]any) (Result, error) {
	return s.call(ctx, "cua_run_code", args, mcp.Meta{"unimi/jpeg": true})
}

func (s *Session) call(ctx context.Context, name string, args map[string]any, meta mcp.Meta) (Result, error) {
	if !slices.Contains(toolNames, name) {
		return Result{}, fmt.Errorf("unsupported DSH CUA tool %q", name)
	}
	if args == nil {
		args = map[string]any{}
	}
	reply, err := s.client.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args, Meta: meta})
	if err != nil {
		return Result{}, err
	}
	result, err := project(reply)
	if meta != nil {
		for _, img := range result.Images {
			if img.MIMEType != "image/jpeg" {
				return Result{}, fmt.Errorf("expected JPEG screenshot")
			}
		}
	}
	return result, err
}

func project(reply *mcp.CallToolResult) (Result, error) {
	result := Result{IsError: reply.IsError}
	var texts []string
	for _, block := range reply.Content {
		switch b := block.(type) {
		case *mcp.TextContent:
			texts = append(texts, b.Text)
		case *mcp.ImageContent:
			if len(result.Images) >= 2 || len(b.Data) > cuaimage.MaxBytes {
				return Result{}, fmt.Errorf("DSH CUA allows at most two images of 2 MiB each")
			}
			img, err := cuaimage.Decode(b.Data, b.MIMEType)
			if err != nil {
				return Result{}, err
			}
			result.Images = append(result.Images, Image{Data: b.Data, Info: cuaimage.Info{
				MIMEType: b.MIMEType, Width: img.Bounds().Dx(), Height: img.Bounds().Dy(), SizeBytes: len(b.Data),
			}})
		default:
			return Result{}, fmt.Errorf("unexpected DSH CUA content %T", block)
		}
	}
	result.Text = strings.Join(texts, "\n")
	return result, nil
}

// Wait 让桌面租约随 SSH 对端退出而释放。
func (s *Session) Wait() error { return s.client.Wait() }
