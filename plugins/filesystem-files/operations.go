package files

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/roles/source"
)

const (
	maxInlineReadBytes   = 1 << 20
	maxSearchLineBytes   = 1 << 20
	maxSearchResultBytes = 512 << 10
)

// StatInput 是 fs.stat 的参数。
type StatInput struct {
	Workspace string `json:"workspace,omitempty" doc:"指定已登记工作区时，路径相对于该根"`
	Path      string `json:"path" doc:"配置根目录内的相对路径，或属于配置根目录的本机绝对路径" min:"1"`
}

// ListInput 是 fs.list 的参数。
type ListInput struct {
	Workspace string `json:"workspace,omitempty" doc:"指定已登记工作区时，路径相对于该根"`
	Path      string `json:"path" doc:"要列举的根目录内目录" min:"1"`
	Recursive bool   `json:"recursive,omitempty" doc:"是否递归列举子目录"`
}

// ReadRange 是按字节计数的左闭右开文本范围。
type ReadRange struct {
	Start int64  `json:"start" doc:"起始字节偏移" min:"0"`
	End   *int64 `json:"end,omitempty" doc:"结束字节偏移，不包含该位置；省略时读到文件末尾" min:"0"`
}

// ReadInput 是 fs.read 的参数。
type ReadInput struct {
	Workspace  string     `json:"workspace,omitempty" doc:"指定已登记工作区时，路径相对于该根"`
	Path       string     `json:"path" doc:"要读取的根目录内普通文件" min:"1"`
	Range      *ReadRange `json:"range,omitempty" doc:"可选的 UTF-8 文本字节范围"`
	Encoding   string     `json:"encoding,omitempty" doc:"文本编码；当前支持 utf-8" enum:"utf-8,UTF-8" default:"utf-8"`
	LineOffset int64      `json:"line_offset,omitempty" doc:"从 0 开始的文本行偏移" min:"0"`
	LineLimit  int64      `json:"line_limit,omitempty" doc:"最多返回的文本行数" min:"1"`
}

// ReadBatchFile describes one file in a deterministic batch read.
type ReadBatchFile struct {
	Path  string     `json:"path" doc:"要读取的根目录内普通文件" min:"1"`
	Range *ReadRange `json:"range,omitempty" doc:"可选的 UTF-8 文本字节范围"`
}

// ReadBatchInput is the default Agent-facing read contract. The byte budgets
// prevent a related-file read from silently consuming the whole context.
type ReadBatchInput struct {
	Files           []ReadBatchFile `json:"files" doc:"要读取的文件列表" min:"1"`
	PerFileMaxBytes int64           `json:"per_file_max_bytes,omitempty" doc:"单文件最大内联字节数" min:"1" default:"1048576"`
	TotalMaxBytes   int64           `json:"total_max_bytes,omitempty" doc:"整批最大内联字节数" min:"1" default:"4194304"`
	Mode            string          `json:"mode,omitempty" doc:"当前只支持 text" enum:"text" default:"text"`
}

// SearchInput 是 fs.search 的参数。
type SearchInput struct {
	Path  string `json:"path" doc:"搜索起点；目录会递归搜索普通文件" min:"1"`
	Query string `json:"query" doc:"按行匹配的 UTF-8 子串" min:"1" max:"4096"`
	Glob  string `json:"glob,omitempty" doc:"可选的相对搜索起点的 path.Match 文件模式" max:"4096"`
}

// WriteInput 是 fs.write 的参数；if_revision 必填，空字符串只表示目标当前不存在。
type WriteInput struct {
	Workspace  string `json:"workspace,omitempty" doc:"指定已登记工作区时，路径相对于该根"`
	Path       string `json:"path" doc:"要写入的根目录内普通文件" min:"1"`
	Content    string `json:"content" doc:"有效 UTF-8 文本，最多 1 MiB" max:"1048576"`
	IfRevision string `json:"if_revision" doc:"必须传入刚读取到的 revision；新文件使用空字符串"`
}

// ReadOutput 是 fs.read 的文本内容与来源信息。
type ReadOutput struct {
	Content    string `json:"content"`
	Revision   string `json:"revision"`
	ServedFrom string `json:"served_from"`
	StaleNote  string `json:"stale_note"`
}

type ReadBatchOutput struct {
	Items      []ReadBatchItem `json:"items"`
	ServedFrom string          `json:"served_from"`
	BudgetUsed int64           `json:"budget_used"`
	StaleNote  string          `json:"stale_note"`
}

type ReadBatchItem struct {
	Path      string `json:"path"`
	Revision  string `json:"revision"`
	Kind      string `json:"kind"`
	MIME      string `json:"mime"`
	LineStart int64  `json:"line_start"`
	LineEnd   int64  `json:"line_end"`
	Truncated bool   `json:"truncated"`
	Content   string `json:"content,omitempty"`
}

// SearchOutput 是文本搜索结果。
type SearchOutput struct {
	Matches []SearchHit `json:"matches"`
}

// SearchHit 是一条按一开始计数的文本行命中。
type SearchHit struct {
	Path string `json:"path"`
	Line int64  `json:"line"`
	Text string `json:"text"`
}

// contextReader 在每次读取前观察操作取消状态。
type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(data []byte) (int, error) {
	if err := contextError(r.ctx); err != nil {
		return 0, err
	}
	return r.r.Read(data)
}

func (m *Module) handleStat(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
	input := args.(StatInput)
	return m.Stat(ctx, input.Path)
}

func (m *Module) handleList(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
	input := args.(ListInput)
	items, err := m.List(ctx, input.Path, source.ListOpt{Recursive: input.Recursive})
	if err != nil {
		return nil, err
	}
	return items, nil
}

func (m *Module) handleRead(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
	input := args.(ReadInput)
	limit := int64(maxInlineReadBytes)
	var start int64
	if input.Range != nil {
		start = input.Range.Start
		if start < 0 || input.Range.End != nil && *input.Range.End < start {
			return nil, errs.New(errs.InvalidInput, "invalid_range", "读取范围必须是非负的左闭右开区间")
		}
		if input.Range.End != nil {
			limit = *input.Range.End - start
			if limit > maxInlineReadBytes {
				return nil, tooLargeRead()
			}
		}
	}
	reader, info, err := m.Open(ctx, input.Path)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	checkedReader := contextReader{ctx: ctx, r: reader}
	if start > 0 {
		_, err := io.CopyN(io.Discard, checkedReader, start)
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, fileError(ctx, err, errs.SideEffectNone)
		}
	}
	readLimit := limit + 1
	if input.Range != nil && input.Range.End != nil {
		readLimit = limit
	}
	content, err := io.ReadAll(io.LimitReader(checkedReader, readLimit))
	if err != nil {
		return nil, fileError(ctx, err, errs.SideEffectNone)
	}
	if (input.Range == nil || input.Range.End == nil) && len(content) > maxInlineReadBytes {
		return nil, tooLargeRead()
	}
	if !utf8.Valid(content) {
		return nil, errs.New(errs.InvalidInput, "invalid_utf8", "读取内容不是有效 UTF-8 文本")
	}
	if input.Encoding != "" && input.Encoding != "utf-8" && input.Encoding != "UTF-8" {
		return nil, errs.New(errs.InvalidInput, "unsupported_encoding", "当前只支持 UTF-8；请先转换文件编码")
	}
	if input.LineOffset > 0 || input.LineLimit > 0 {
		lines := strings.Split(string(content), "\n")
		start := input.LineOffset
		if start > int64(len(lines)) {
			start = int64(len(lines))
		}
		end := int64(len(lines))
		if input.LineLimit > 0 && start+input.LineLimit < end {
			end = start + input.LineLimit
		}
		content = []byte(strings.Join(lines[start:end], "\n"))
	}
	if err := m.verifyReadRevision(ctx, input.Path, info.Revision); err != nil {
		return nil, err
	}
	return ReadOutput{Content: string(content), Revision: info.Revision, ServedFrom: "local"}, nil
}

func (m *Module) verifyReadRevision(ctx context.Context, filePath, revision string) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	currentReader, current, err := m.Open(ctx, filePath)
	if err != nil {
		if standard, ok := err.(*errs.Error); ok && standard.Code == errs.NotFound {
			return conflict()
		}
		return err
	}
	_ = currentReader.Close()
	if current.Revision != revision {
		return conflict()
	}
	return nil
}

func (m *Module) handleReadBatch(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
	input := args.(ReadBatchInput)
	if len(input.Files) == 0 {
		return nil, errs.New(errs.InvalidInput, "files_required", "批量读取至少需要一个文件")
	}
	if input.Mode != "" && input.Mode != "text" {
		return nil, errs.New(errs.InvalidInput, "read_batch_mode_unsupported", "批量读取当前只支持 text 模式")
	}
	perFile := input.PerFileMaxBytes
	if perFile == 0 {
		perFile = maxInlineReadBytes
	}
	if perFile > maxInlineReadBytes {
		perFile = maxInlineReadBytes
	}
	total := input.TotalMaxBytes
	if total == 0 {
		total = 4 * maxInlineReadBytes
	}
	if total < 1 {
		return nil, errs.New(errs.InvalidInput, "read_batch_budget_invalid", "批量读取总预算必须为正数")
	}
	files := append([]ReadBatchFile(nil), input.Files...)
	sort.SliceStable(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	result := ReadBatchOutput{Items: make([]ReadBatchItem, 0, len(files)), ServedFrom: "local"}
	for _, file := range files {
		if err := contextError(ctx); err != nil {
			return nil, err
		}
		read, err := m.handleRead(ctx, ReadInput{Path: file.Path, Range: file.Range}, nil)
		if err != nil {
			return nil, err
		}
		output := read.(ReadOutput)
		if int64(len(output.Content)) > perFile || result.BudgetUsed+int64(len(output.Content)) > total {
			return nil, tooLargeRead()
		}
		result.BudgetUsed += int64(len(output.Content))
		lines := int64(0)
		if output.Content != "" {
			lines = int64(strings.Count(output.Content, "\n")) + 1
		}
		result.Items = append(result.Items, ReadBatchItem{Path: file.Path, Revision: output.Revision, Kind: "text", MIME: "text/plain", LineStart: 1, LineEnd: lines, Content: output.Content})
	}
	return result, nil
}

func tooLargeRead() error {
	return errs.New(errs.InvalidInput, "too_large", "内联文本读取上限为 1 MiB；本机资源流尚未实现")
}

func (m *Module) handleWrite(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
	input := args.(WriteInput)
	return m.Write(ctx, input.Path, strings.NewReader(input.Content), input.IfRevision)
}

func (m *Module) handleSearch(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
	input := args.(SearchInput)
	if !utf8.ValidString(input.Query) || strings.ContainsAny(input.Query, "\r\n") {
		return nil, errs.New(errs.InvalidInput, "invalid_query", "搜索内容必须是有效 UTF-8 单行文本")
	}
	if input.Glob != "" {
		if _, err := path.Match(input.Glob, ""); err != nil {
			return nil, errs.New(errs.InvalidInput, "invalid_glob", "glob 必须符合 path.Match 模式语法")
		}
	}
	searchRoot, err := m.normalizePath(input.Path)
	if err != nil {
		return nil, err
	}
	rootInfo, err := m.root.Stat(filepath.FromSlash(searchRoot))
	if err != nil {
		return nil, fileError(ctx, err, errs.SideEffectNone)
	}
	matches := make([]SearchHit, 0)
	resultBytes := 0
	if rootInfo.IsDir() {
		err = m.searchDirectory(ctx, searchRoot, searchRoot, input, &matches, &resultBytes)
	} else if rootInfo.Mode().IsRegular() {
		err = m.searchFile(ctx, searchRoot, searchRoot, input, &matches, &resultBytes)
	} else {
		err = errs.New(errs.InvalidInput, "not_regular_file", "搜索路径必须是目录或普通文件")
	}
	if err != nil {
		return nil, err
	}
	return SearchOutput{Matches: matches}, nil
}

func (m *Module) searchDirectory(ctx context.Context, directory, searchRoot string, input SearchInput, matches *[]SearchHit, resultBytes *int) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	file, err := m.root.Open(filepath.FromSlash(directory))
	if err != nil {
		return fileError(ctx, err, errs.SideEffectNone)
	}
	stat, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return fileError(ctx, err, errs.SideEffectNone)
	}
	if !stat.IsDir() {
		_ = file.Close()
		return nil
	}
	entries, err := file.ReadDir(-1)
	_ = file.Close()
	if err != nil {
		return fileError(ctx, err, errs.SideEffectNone)
	}
	for _, entry := range entries {
		child := path.Join(directory, entry.Name())
		childInfo, err := m.root.Lstat(filepath.FromSlash(child))
		if err != nil {
			return fileError(ctx, err, errs.SideEffectNone)
		}
		if childInfo.Mode()&fs.ModeSymlink != 0 {
			continue
		}
		if childInfo.IsDir() {
			if err := m.searchDirectory(ctx, child, searchRoot, input, matches, resultBytes); err != nil {
				return err
			}
			continue
		}
		if childInfo.Mode().IsRegular() {
			if err := m.searchFile(ctx, child, searchRoot, input, matches, resultBytes); err != nil {
				return err
			}
		}
	}
	return nil
}

func (m *Module) searchFile(ctx context.Context, filePath, searchRoot string, input SearchInput, matches *[]SearchHit, resultBytes *int) error {
	relative, err := filepath.Rel(filepath.FromSlash(searchRoot), filepath.FromSlash(filePath))
	if err != nil {
		return errs.Wrap(err, errs.Internal, "path_relation_failed", "无法计算搜索结果路径")
	}
	relative = filepath.ToSlash(relative)
	if filePath == searchRoot {
		relative = path.Base(filePath)
	}
	if input.Glob != "" {
		matched, err := path.Match(input.Glob, relative)
		if err != nil {
			return errs.Wrap(err, errs.Internal, "validated_glob_failed", "已验证的 glob 模式无法匹配路径")
		}
		if !matched {
			return nil
		}
	}
	file, err := m.root.Open(filepath.FromSlash(filePath))
	if err != nil {
		return fileError(ctx, err, errs.SideEffectNone)
	}
	defer file.Close()
	stat, err := file.Stat()
	if err != nil {
		return fileError(ctx, err, errs.SideEffectNone)
	}
	if !stat.Mode().IsRegular() {
		return nil
	}
	return m.scanSearchFile(ctx, filePath, file, input, matches, resultBytes)
}

func (m *Module) scanSearchFile(ctx context.Context, filePath string, file io.Reader, input SearchInput, matches *[]SearchHit, resultBytes *int) error {
	reader := bufio.NewReaderSize(file, 64<<10)
	lineBytes := make([]byte, 0, 256)
	var lineNumber int64
	for {
		if err := contextError(ctx); err != nil {
			return err
		}
		fragment, readErr := reader.ReadSlice('\n')
		lineBytes = append(lineBytes, fragment...)
		if len(lineBytes) > maxSearchLineBytes {
			return errs.New(errs.InvalidInput, "too_large", "搜索遇到超过 1 MiB 的单行文本")
		}
		if readErr == nil {
			lineNumber++
			if err := m.processSearchLine(filePath, lineNumber, lineBytes, input.Query, matches, resultBytes); err != nil {
				return err
			}
			lineBytes = lineBytes[:0]
			continue
		}
		if errors.Is(readErr, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(readErr, io.EOF) {
			if len(lineBytes) > 0 {
				lineNumber++
				if err := m.processSearchLine(filePath, lineNumber, lineBytes, input.Query, matches, resultBytes); err != nil {
					return err
				}
			}
			return nil
		}
		return fileError(ctx, readErr, errs.SideEffectNone)
	}
}

func (*Module) processSearchLine(filePath string, lineNumber int64, raw []byte, query string, matches *[]SearchHit, resultBytes *int) error {
	if len(raw) > 0 && raw[len(raw)-1] == '\n' {
		raw = raw[:len(raw)-1]
	}
	if !utf8.Valid(raw) {
		return errs.New(errs.InvalidInput, "invalid_utf8", "搜索路径包含非 UTF-8 文本")
	}
	text := string(raw)
	if !strings.Contains(text, query) {
		return nil
	}
	hit := SearchHit{Path: filePath, Line: lineNumber, Text: text}
	encoded, err := json.Marshal(hit)
	if err != nil {
		return errs.Wrap(err, errs.Internal, "search_hit_encode_failed", "无法编码搜索结果")
	}
	if *resultBytes+len(encoded)+1 > maxSearchResultBytes {
		return errs.New(errs.InvalidInput, "too_large", "搜索结果超过 512 KiB，资源流尚未实现")
	}
	*resultBytes += len(encoded) + 1
	*matches = append(*matches, hit)
	return nil
}
