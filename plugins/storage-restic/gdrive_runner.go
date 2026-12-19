package restic

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/wqfc09/unimi/core/contract/errs"
)

const (
	maxSnapshotIndexBytes = 16 << 10
	maxRcloneConfigBytes  = 64 << 10
)

// RcloneIndexRunner 是节点本地的 GDrive 索引执行缝隙。
// 配置内容由受信任的 OAuth/Secret 装配器提供；本类型只在一次操作期间
// 写入 0600 临时文件，绝不把令牌放入 argv、日志或持久化配置。
type RcloneIndexRunner struct {
	Binary  string
	TempDir string
}

func (r RcloneIndexRunner) validate() error {
	if r.Binary == "" || !filepath.IsAbs(r.Binary) {
		return errs.New(errs.InvalidInput, "rclone_binary_invalid", "rclone 必须使用绝对路径")
	}
	info, err := os.Stat(r.Binary)
	if err != nil || info.IsDir() || info.Mode()&0111 == 0 {
		return errs.New(errs.Unavailable, "rclone_binary_unavailable", "rclone 二进制不可执行")
	}
	return nil
}

func validateIndexConfig(config []byte) error {
	if len(config) == 0 || len(config) > maxRcloneConfigBytes {
		return errs.New(errs.InvalidInput, "rclone_config_invalid", "rclone 临时配置大小无效")
	}
	return nil
}

func indexObject(c GDriveConfig, workspace, snapshot string) (string, error) {
	index, err := SnapshotIndexPath(workspace, snapshot)
	if err != nil {
		return "", err
	}
	if err := c.Validate(); err != nil {
		return "", err
	}
	return c.Remote + ":" + strings.Trim(c.Root, "/") + "/" + index, nil
}

// ReadIndex 读取一个经过严格校验的 Snapshot index。真实权限仍由临时
// rclone 配置和节点上的 Secret/OAuth 装配器决定。
func (r RcloneIndexRunner) ReadIndex(ctx context.Context, c GDriveConfig, workspace, snapshot string, config []byte) ([]byte, error) {
	if err := r.validate(); err != nil {
		return nil, err
	}
	if err := validateIndexConfig(config); err != nil {
		return nil, err
	}
	object, err := indexObject(c, workspace, snapshot)
	if err != nil {
		return nil, err
	}
	configPath, cleanup, err := PrepareEphemeralConfig(r.TempDir, config)
	if err != nil {
		return nil, errs.Wrap(err, errs.Unavailable, "rclone_config_prepare_failed", "无法准备 rclone 临时配置")
	}
	defer cleanup()
	cmd := exec.CommandContext(ctx, r.Binary, "--config", configPath, "cat", object)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LANG=C", "LC_ALL=C", "HOME=/nonexistent"}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, errs.New(errs.Internal, "rclone_output_pipe_failed", "无法创建 rclone 输出管道")
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		return nil, commandError(ctx, err, false)
	}
	data, readErr := io.ReadAll(io.LimitReader(stdout, maxSnapshotIndexBytes+1))
	if len(data) > maxSnapshotIndexBytes {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, errs.New(errs.InvalidInput, "snapshot_index_record_invalid", "Snapshot index 超过 16 KiB 上限")
	}
	waitErr := cmd.Wait()
	if readErr != nil {
		return nil, errs.Wrap(readErr, errs.Unavailable, "rclone_read_failed", "无法读取远端 Snapshot index")
	}
	if waitErr != nil {
		return nil, commandError(ctx, waitErr, false)
	}
	if len(data) == 0 {
		return nil, errs.New(errs.Unavailable, "snapshot_index_missing", "远端 Snapshot index 为空")
	}
	if _, err := DecodeSnapshotIndex(data); err != nil {
		return nil, err
	}
	return data, nil
}

// WriteIndex 只允许写入 append-only 存放位置，并在子进程结束后删除临时配置。
func (r RcloneIndexRunner) WriteIndex(ctx context.Context, c GDriveConfig, workspace, snapshot string, config, data []byte) error {
	if err := r.validate(); err != nil {
		return err
	}
	if c.Access != "append-only" {
		return errs.New(errs.PermissionDenied, "gdrive_index_write_forbidden", "只读 GDrive 存放位置不能写入 Snapshot index")
	}
	if err := validateIndexConfig(config); err != nil {
		return err
	}
	if len(data) == 0 || len(data) > maxSnapshotIndexBytes {
		return errs.New(errs.InvalidInput, "snapshot_index_record_invalid", "Snapshot index 大小无效")
	}
	if _, err := DecodeSnapshotIndex(data); err != nil {
		return err
	}
	object, err := indexObject(c, workspace, snapshot)
	if err != nil {
		return err
	}
	configPath, cleanup, err := PrepareEphemeralConfig(r.TempDir, config)
	if err != nil {
		return errs.Wrap(err, errs.Unavailable, "rclone_config_prepare_failed", "无法准备 rclone 临时配置")
	}
	defer cleanup()
	cmd := exec.CommandContext(ctx, r.Binary, "--config", configPath, "rcat", object)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LANG=C", "LC_ALL=C", "HOME=/nonexistent"}
	cmd.Stdin = bytes.NewReader(data)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		return commandError(ctx, err, true)
	}
	return nil
}
