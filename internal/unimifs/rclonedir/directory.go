// Package rclonedir 只读取已配置的普通远端目录，不执行备份或同步。
package rclonedir

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/wqfc09/unimi/unimifs"
)

type Directory struct{ binary, config, remote, folderID string }
type Entry struct {
	Name    string
	IsDir   bool
	Size    int64
	ModTime time.Time
	ID      string
}

var remoteName = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]+$`)

func Open(ctx context.Context, binary, config, remote string) (*Directory, error) {
	name, root, ok := strings.Cut(remote, ":")
	if !ok || !remoteName.MatchString(name) || unimifs.CheckPath(root) != nil || strings.ContainsAny(root, "\r\n") {
		return nil, errors.New("须指定固定的 remote:子目录")
	}
	if !filepath.IsAbs(binary) || !filepath.IsAbs(config) {
		return nil, errors.New("rclone 程序及配置均须使用绝对路径")
	}
	info, err := os.Stat(config)
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("无法读取指定的 rclone 配置")
	}
	d := &Directory{binary: binary, config: config, remote: remote}
	var data bytes.Buffer
	if err := d.run(ctx, &data, 64<<10, "listremotes", "--json", "--name", name); err != nil {
		return nil, err
	}
	var remotes []struct{ Name, Type, Source string }
	if json.Unmarshal(data.Bytes(), &remotes) != nil || len(remotes) != 1 || remotes[0].Name != name || remotes[0].Source != "file" || (remotes[0].Type != "drive" && remotes[0].Type != "local") {
		return nil, errors.New("配置中须有唯一同名的 drive 或 local 远端")
	}
	if remotes[0].Type == "drive" {
		// 从配置授予的根逐层确认目录名唯一。后续只按目录 ID 进入，防止同名目录改写目标。
		d.remote = name + ":"
		for part := range strings.SplitSeq(root, "/") {
			var data bytes.Buffer
			if err := d.run(ctx, &data, 16<<20, "lsjson", "--dirs-only", d.remote); err != nil {
				return nil, err
			}
			var entries []Entry
			if json.Unmarshal(data.Bytes(), &entries) != nil {
				return nil, errors.New("rclone 目录响应无效")
			}
			item, err := unique(entries, part)
			if err != nil {
				return nil, err
			}
			if !item.IsDir || item.ID == "" {
				return nil, errors.New("无法确认 Drive 目录标识")
			}
			d.folderID = item.ID
		}
	} else {
		current := filepath.Dir(config)
		for part := range strings.SplitSeq(root, "/") {
			current = filepath.Join(current, part)
			entry, err := os.Lstat(current)
			if err != nil || !entry.IsDir() {
				return nil, errors.New("local 子目录必须位于配置目录下且不经过符号链接")
			}
		}
	}
	return d, nil
}

// 远端凭据只由 rclone 从指定配置读取。禁用环境覆盖、密码询问及 Drive 快捷方式。
func (d *Directory) run(ctx context.Context, out io.Writer, limit int64, args ...string) error {
	options := []string{"--config", d.config, "--ask-password=false", "--drive-skip-shortcuts", "--drive-skip-gdocs", "--copy-links=false"}
	if d.folderID != "" {
		options = append(options, "--drive-root-folder-id="+d.folderID)
	}
	cmd := exec.CommandContext(ctx, d.binary, append(options, args...)...)
	cmd.Dir = filepath.Dir(d.config)
	cmd.Env = []string{"LANG=C", "LC_ALL=C"}
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return errors.New("无法读取 rclone 输出")
	}
	if err := cmd.Start(); err != nil {
		return errors.New("无法启动指定的 rclone 程序")
	}
	n, copyErr := io.Copy(out, io.LimitReader(pipe, limit+1))
	if copyErr != nil || n > limit {
		_ = cmd.Process.Kill()
	}
	runErr := cmd.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if copyErr != nil {
		return errors.New("无法接收 rclone 输出")
	}
	if n > limit {
		return errors.New("远端返回的数据超过预期大小")
	}
	if runErr != nil {
		return errors.New("rclone 读取失败，请检查目标、配置及访问权限")
	}
	return nil
}

func (d *Directory) target(name string) string {
	if name == "." {
		return d.remote
	}
	if d.folderID != "" {
		return d.remote + name
	}
	return d.remote + "/" + name
}

func unique(items []Entry, name string) (Entry, error) {
	var match *Entry
	for i := range items {
		if items[i].Name != name {
			continue
		}
		if match != nil {
			return Entry{}, errors.New("远端存在同名对象，无法确定唯一来源")
		}
		match = &items[i]
	}
	if match == nil {
		return Entry{}, os.ErrNotExist
	}
	return *match, nil
}

func (d *Directory) entries(ctx context.Context, dir string) ([]Entry, error) {
	var data bytes.Buffer
	target := d.target(dir)
	if err := d.run(ctx, &data, 16<<20, "lsjson", target); err != nil {
		return nil, err
	}
	var items []Entry
	if json.Unmarshal(data.Bytes(), &items) != nil || items == nil {
		return nil, errors.New("rclone 目录响应无效")
	}
	return items, nil
}

// Drive 允许同一父目录中出现多个同名对象。按层查找，避免 rclone 自动任选一个。
func (d *Directory) lookup(ctx context.Context, name string) (Entry, error) {
	if err := unimifs.CheckPath(name); err != nil {
		return Entry{}, err
	}
	dir := "."
	var item Entry
	for part := range strings.SplitSeq(name, "/") {
		items, err := d.entries(ctx, dir)
		if err != nil {
			return Entry{}, err
		}
		item, err = unique(items, part)
		if err != nil {
			return Entry{}, err
		}
		dir = path.Join(dir, part)
		if dir != name && !item.IsDir {
			return Entry{}, errors.New("路径中包含非目录对象")
		}
	}
	return item, nil
}

func (d *Directory) List(ctx context.Context, name string) ([]Entry, error) {
	if name != "." {
		item, err := d.lookup(ctx, name)
		if err != nil {
			return nil, err
		}
		if !item.IsDir {
			return nil, errors.New("请选择普通目录")
		}
	}
	return d.entries(ctx, name)
}

func (d *Directory) Get(ctx context.Context, remote string, root *os.Root, local string) error {
	before, err := d.lookup(ctx, remote)
	if err != nil {
		return err
	}
	if before.IsDir || before.ModTime.IsZero() || (d.folderID != "" && before.ID == "") {
		return errors.New("需要有版本时间的普通文件")
	}
	return unimifs.ReceiveNew(ctx, root, local, before.Size, func(out io.Writer) error {
		if err := d.run(ctx, out, before.Size, "cat", d.target(remote)); err != nil {
			return err
		}
		after, err := d.lookup(ctx, remote)
		if err != nil {
			return err
		}
		if after.IsDir || after.ID != before.ID || after.Size != before.Size || !after.ModTime.Equal(before.ModTime) {
			return errors.New("取件期间远端对象发生变化")
		}
		return nil
	})
}
