// Package wslhelper 负责 Windows 到 WSL 的一次性工作副本导入与本机启动。
package wslhelper

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

const DefaultUnimiPath = "/usr/local/bin/unimi"

type Distribution struct {
	Name    string `json:"name"`
	Running bool   `json:"running"`
}

type ImportReceipt struct {
	ID        string `json:"import_id"`
	Workspace string `json:"workspace"`
}

type Target struct {
	Distribution string
	User         string
	Home         string
	Unimi        string
}

// Runner 运行具有显式参数边界的系统 WSL 命令。
type Runner func(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, args ...string) error

func List(ctx context.Context, run Runner) ([]Distribution, error) {
	installed, err := listNames(ctx, run, "--list", "--quiet")
	if err != nil {
		return nil, err
	}
	if len(installed) == 0 {
		return []Distribution{}, nil
	}
	running, err := listNames(ctx, run, "--list", "--running", "--quiet")
	if err != nil {
		return nil, err
	}
	active := make(map[string]bool, len(running))
	for _, name := range running {
		active[strings.ToLower(name)] = true
	}
	result := make([]Distribution, 0, len(installed))
	for _, name := range installed {
		result = append(result, Distribution{Name: name, Running: active[strings.ToLower(name)]})
	}
	return result, nil
}

func listNames(ctx context.Context, run Runner, args ...string) ([]string, error) {
	var stdout, stderr bytes.Buffer
	if err := run(ctx, nil, &stdout, &stderr, args...); err != nil {
		return nil, fmt.Errorf("读取 WSL 发行版列表: %w: %s", err, strings.TrimSpace(decodeWindowsOutput(stderr.Bytes())))
	}
	var names []string
	for _, line := range strings.Split(decodeWindowsOutput(stdout.Bytes()), "\n") {
		name := strings.TrimRight(line, "\r")
		if name == "" {
			continue
		}
		if !validDistribution(name) {
			return nil, errors.New("WSL 返回的发行版列表格式无效")
		}
		names = append(names, name)
	}
	return names, nil
}

func decodeWindowsOutput(data []byte) string {
	order := binary.ByteOrder(binary.LittleEndian)
	switch {
	case bytes.HasPrefix(data, []byte{0xFF, 0xFE}):
		data = data[2:]
	case bytes.HasPrefix(data, []byte{0xFE, 0xFF}):
		data, order = data[2:], binary.BigEndian
	case !bytes.Contains(data, []byte{0}):
		return strings.TrimPrefix(string(data), "\uFEFF")
	}
	if len(data)%2 != 0 {
		return "\x00"
	}
	words := make([]uint16, len(data)/2)
	for i := range words {
		words[i] = order.Uint16(data[i*2:])
	}
	return strings.TrimRight(string(utf16.Decode(words)), "\x00")
}

func validDistribution(name string) bool {
	return name != "" && len(name) <= 256 && !strings.HasPrefix(name, "-") && strings.TrimSpace(name) == name &&
		utf8.ValidString(name) && !strings.ContainsRune(name, '\uFFFD') && !strings.ContainsAny(name, `/\"`) && strings.IndexFunc(name, unicode.IsControl) < 0
}

func validLinuxPath(value string) bool {
	return path.IsAbs(value) && path.Clean(value) == value && value != "/" && utf8.ValidString(value) && !strings.ContainsAny(value, `\"`) && strings.IndexFunc(value, unicode.IsControl) < 0
}

func (t Target) command(ctx context.Context, run Runner, action string) ([]string, error) {
	if !validDistribution(t.Distribution) || !validLinuxPath(t.Home) || !validLinuxPath(t.Unimi) || path.Base(t.Unimi) != "unimi" {
		return nil, errors.New("需要有效的发行版名、Linux Home 绝对路径和 Linux unimi 可执行文件路径")
	}
	if t.User != "" && (strings.HasPrefix(t.User, "-") || t.User == "root" || t.User == "0" || strings.ContainsAny(t.User, `/\:"`) || strings.IndexFunc(t.User, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0) {
		return nil, errors.New("请指定普通 Linux 用户名，或省略 --user 使用发行版默认用户")
	}
	installed, err := listNames(ctx, run, "--list", "--quiet")
	if err != nil {
		return nil, err
	}
	for _, name := range installed {
		if strings.EqualFold(name, t.Distribution) {
			args := []string{"--distribution", name}
			if t.User != "" {
				args = append(args, "--user", t.User)
			}
			args = append(args, "--cd", "/", "--exec", t.Unimi, "--home", t.Home)
			if action == "status" {
				args = append(args, "--json")
			}
			return append(args, "wsl", action), nil
		}
	}
	return nil, fmt.Errorf("未找到 WSL 发行版 %q", t.Distribution)
}

func Import(ctx context.Context, run Runner, target Target, source fs.FS, stderr io.Writer) (ImportReceipt, error) {
	args, err := target.command(ctx, run, "receive")
	if err != nil {
		return ImportReceipt{}, err
	}
	input, output := io.Pipe()
	written := make(chan error, 1)
	go func() {
		err := writeWire(ctx, output, source)
		_ = output.CloseWithError(err)
		written <- err
	}()
	var stdout bytes.Buffer
	runErr := run(ctx, input, &stdout, stderr, args...)
	_ = input.Close()
	writeErr := <-written
	if err := errors.Join(runErr, writeErr); err != nil {
		return ImportReceipt{}, fmt.Errorf("WSL 工作副本导入失败: %w", err)
	}
	var receipt ImportReceipt
	if err := json.Unmarshal([]byte(decodeWindowsOutput(stdout.Bytes())), &receipt); err != nil || !validImportID(receipt.ID) || !validLinuxPath(receipt.Workspace) ||
		receipt.Workspace != path.Join(target.Home, importsName, receipt.ID, "workspace") {
		return ImportReceipt{}, errors.New("WSL 未返回可确认的导入回执")
	}
	return receipt, nil
}

// Status 只返回指定 Home 的原始 local.status 结果，不接受外部操作名。
func Status(ctx context.Context, run Runner, target Target, stdout, stderr io.Writer) error {
	args, err := target.command(ctx, run, "status")
	if err != nil {
		return err
	}
	var result, diagnostics bytes.Buffer
	runErr := run(ctx, nil, &result, &diagnostics, args...)
	if diagnostics.Len() != 0 {
		if _, err := io.WriteString(stderr, decodeWindowsOutput(diagnostics.Bytes())); err != nil {
			return errors.Join(runErr, err)
		}
	}
	data := decodeWindowsOutput(result.Bytes())
	if !json.Valid([]byte(data)) {
		if runErr != nil {
			return fmt.Errorf("WSL 节点状态查询失败: %w: %s", runErr, strings.TrimSpace(data))
		}
		return errors.New("WSL 未返回有效的节点状态 JSON")
	}
	_, err = io.WriteString(stdout, data)
	return errors.Join(runErr, err)
}

func Serve(ctx context.Context, run Runner, target Target, imported string, stdout, stderr io.Writer) error {
	if !validImportID(imported) {
		return errors.New("需要有效的工作副本导入编号")
	}
	args, err := target.command(ctx, run, "serve")
	if err != nil {
		return err
	}
	return run(ctx, nil, stdout, stderr, append(args, "--import", imported)...)
}
