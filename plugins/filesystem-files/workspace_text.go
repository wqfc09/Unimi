package files

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
)

const maxExcerptBytes = 16 << 10

type EditInput struct {
	Workspace string `json:"workspace" min:"1"`
	Path      string `json:"path" min:"1"`
	Old       string `json:"old" doc:"只匹配一处的非空原文"`
	New       string `json:"new" doc:"替换后的文本，空字符串表示删除原文"`
	Revision  string `json:"revision" doc:"读取文件时得到的版本"`
}

type ExcerptInput struct {
	Workspace string `json:"workspace" min:"1"`
	Path      string `json:"path" min:"1"`
	Query     string `json:"query,omitempty" max:"4096" doc:"单行子串，筛选时每行附带从 1 开始的源行号"`
	Offset    int64  `json:"offset,omitempty" min:"0" doc:"从 0 开始的行偏移"`
	Limit     int64  `json:"limit,omitempty" min:"1" max:"200" default:"80" doc:"最多返回的行数"`
}

type ExcerptOutput struct {
	Content       string `json:"content"`
	Revision      string `json:"revision"`
	Offset        int64  `json:"offset"`
	NextOffset    int64  `json:"next_offset"`
	Truncated     bool   `json:"truncated"`
	LineTruncated bool   `json:"line_truncated" doc:"首行超过字节上限，返回命中片段或无筛选时的前缀，下一偏移指向下一行"`
}

func (m *Module) handleEdit(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
	in := args.(EditInput)
	if strings.TrimSpace(in.Workspace) == "" {
		return nil, errs.New(errs.InvalidInput, "workspace_required", "必须指定工作区")
	}
	value, err := m.handleRead(ctx, ReadInput{Path: in.Path}, nil)
	if err != nil {
		return nil, err
	}
	file := value.(ReadOutput)
	if in.Revision == "" || in.Revision != file.Revision {
		return nil, conflict()
	}
	index := strings.Index(file.Content, in.Old)
	if in.Old == "" || index < 0 || index != strings.LastIndex(file.Content, in.Old) {
		return nil, errs.New(errs.Conflict, "cloud_edit_ambiguous", "原文必须非空且只匹配一处")
	}
	return m.Write(ctx, in.Path, strings.NewReader(strings.Replace(file.Content, in.Old, in.New, 1)), in.Revision)
}

func (m *Module) handleExcerpt(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
	in := args.(ExcerptInput)
	if strings.TrimSpace(in.Workspace) == "" {
		return nil, errs.New(errs.InvalidInput, "workspace_required", "必须指定工作区")
	}
	if in.Offset < 0 || in.Limit < 0 || in.Limit > 200 {
		return nil, errs.New(errs.InvalidInput, "invalid_range", "行偏移须非负，行数须在 1 到 200 之间")
	}
	if len(in.Query) > 4096 || !utf8.ValidString(in.Query) || strings.ContainsAny(in.Query, "\r\n") {
		return nil, errs.New(errs.InvalidInput, "invalid_query", "搜索内容须为最多 4096 字节的 UTF-8 单行文本")
	}
	if in.Limit == 0 {
		in.Limit = 80
	}
	file, info, err := m.Open(ctx, in.Path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	out := ExcerptOutput{Revision: info.Revision, Offset: in.Offset, NextOffset: in.Offset}
	reader := bufio.NewReaderSize(contextReader{ctx: ctx, r: file}, maxExcerptBytes+utf8.UTFMax)
	var content strings.Builder
	var count int64
	query := []byte(in.Query)
	for line := int64(0); ; line++ {
		part, index, err := readExcerptLine(reader, query, line < in.Offset)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fileError(ctx, err, errs.SideEffectNone)
		}
		if line < in.Offset {
			continue
		}
		if index < 0 {
			out.NextOffset = line + 1
			continue
		}
		prefix := ""
		if in.Query != "" {
			prefix = strconv.FormatInt(line+1, 10) + ": "
		}
		if count > 0 {
			if count == in.Limit || content.Len()+1+len(prefix)+len(part) > maxExcerptBytes {
				out.Truncated = true
				break
			}
			content.WriteByte('\n')
		}
		if end := maxExcerptBytes - len(prefix); len(part) > end {
			start := max(0, index+len(query)-end)
			for start < index && !utf8.RuneStart(part[start]) {
				start++
			}
			end = min(start+end, len(part))
			for end < len(part) && end > start && !utf8.RuneStart(part[end]) {
				end--
			}
			part = part[start:end]
			out.Truncated, out.LineTruncated = true, true
		}
		if !utf8.Valid(part) {
			return nil, errs.New(errs.InvalidInput, "invalid_utf8", "读取内容不是有效 UTF-8 文本")
		}
		content.WriteString(prefix)
		content.Write(part)
		count++
		out.NextOffset = line + 1
		if out.LineTruncated {
			break
		}
	}
	if err := m.verifyReadRevision(ctx, in.Path, info.Revision); err != nil {
		return nil, err
	}
	out.Content = content.String()
	return out, nil
}

// 保留相邻两段，既能查找跨段的关键词，也能截取命中前的上下文。
func readExcerptLine(reader *bufio.Reader, query []byte, skip bool) ([]byte, int, error) {
	var window []byte
	for first := true; ; first = false {
		part, err := reader.ReadSlice('\n')
		if err == io.EOF && len(part) == 0 && first {
			return nil, -1, io.EOF
		}
		if err != nil && err != io.EOF && err != bufio.ErrBufferFull {
			return nil, -1, err
		}
		if !skip {
			part = bytes.TrimSuffix(part, []byte{'\n'})
			search := part
			if window != nil {
				search = append(window, part...)
			}
			if index := bytes.Index(search, query); index >= 0 {
				return search, index, nil
			}
			if err == bufio.ErrBufferFull {
				if window == nil {
					window = make([]byte, 0, 2*reader.Size())
				}
				window = append(window[:0], part...)
			}
		}
		if err != bufio.ErrBufferFull {
			return nil, -1, nil
		}
	}
}
