//go:build darwin || linux

package sshfs

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"time"
)

type volume struct {
	id, source string
	safe       bool
}

func emptyPoint(path string) (string, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return "", errors.New("挂载点须使用规范绝对路径")
	}
	// macOS 的 /tmp 是别名。解析父目录后按系统挂载表中的实际路径核对。
	parent, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	point := filepath.Join(parent, filepath.Base(path))
	v, err := mounted(point)
	if err != nil {
		return "", err
	}
	if v.id != "" {
		return "", errors.New("目录已挂载")
	}
	info, err := os.Lstat(point)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", errors.New("挂载点须为真实目录，不能使用符号链接")
	}
	items, err := os.ReadDir(point)
	if err != nil {
		return "", err
	}
	if len(items) != 0 {
		return "", errors.New("须选择空目录挂载")
	}
	return point, nil
}

func (c Config) mount(ctx context.Context, h *Handle) error {
	binary, mountpoint := c.Binary, c.Mountpoint
	if c.Open == nil {
		return errors.New("需要已授权的 SFTP 通道")
	}
	if !filepath.IsAbs(binary) {
		return errors.New("sshfs 须使用绝对路径")
	}
	point, err := emptyPoint(mountpoint)
	if err != nil {
		return err
	}
	_, err = exec.LookPath(binary)
	var tool string
	if err == nil {
		tool, err = unmountTool()
	}
	if err != nil {
		return fmt.Errorf("%s 挂载依赖不可用，请用 list/get 取到普通目录: %w", backend, err)
	}
	// 运行中取消先正常卸载，再关闭连接。建连期间仍响应取消并限制子系统等待。
	transport, closeTransport := context.WithCancel(context.WithoutCancel(ctx))
	defer closeTransport()
	stop := context.AfterFunc(ctx, closeTransport)
	limit := time.AfterFunc(15*time.Second, closeTransport)
	stream, err := c.Open(transport)
	if stream != nil {
		defer stream.Close()
	}
	timedOut := !limit.Stop()
	stop()

	if ctx.Err() != nil {
		return ctx.Err()
	}
	if timedOut {
		return errors.New("SSH 连接或 SFTP 子系统启动超时")
	}
	if err != nil {
		return fmt.Errorf("建立只读通道失败: %w", err)
	}
	if stream == nil {
		return errors.New("未提供 SFTP 流")
	}
	if checked, err := emptyPoint(point); err != nil || checked != point {
		if err == nil {
			return errors.New("挂载点路径已变化")
		}
		return err
	}
	return runMount(ctx, binary, point, tool, stream, h, c.Check)
}

func runMount(ctx context.Context, binary, point, tool string, stream io.ReadWriter, h *Handle, check func(context.Context) error) error {
	token := "unimifs-" + rand.Text()
	opts := "passive,ro,nosuid,nodev,noexec,dir_cache=no,attr_timeout=0,entry_timeout=0,negative_timeout=0,fsname=" + token + backendOptions
	cmd := exec.Command(binary, ":/", point, "-f", "-o", opts)
	// Ctrl-C 先交给管理进程，避免子进程抢先退出。
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stderr = os.Stderr
	input, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer input.Close()
	// 独立持有读端，Wait 不依赖向 SSH 写入的协程结束。
	output, writer, err := os.Pipe()
	if err != nil {
		return err
	}
	defer output.Close()
	cmd.Stdout = writer
	err = cmd.Start()
	writer.Close()
	if err != nil {
		return fmt.Errorf("SSHFS 启动失败: %w", err)
	}
	fmt.Fprintf(os.Stderr, "%s 启动中 %q，单文件上限 64 MiB\n", backend, point)
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait(); close(exited) }()
	lost := make(chan error, 2)
	go func() { _, err := io.Copy(input, stream); lost <- err }()
	go func() { _, err := io.Copy(stream, output); lost <- err }()
	id, cause := monitor(ctx, point, token, exited, lost, h, check)
	if cause != nil {
		h.set(Disconnected, cause)
	} else {
		h.set(Stopping, nil)
	}
	cleanup := detach(point, tool, token, id)
	// 忙卷仍有用户在读。直接断流会使 SSHFS 自行摘卷，先保留连接等正常卸载。
	if cleanup != nil && cause == nil && id != "" {
		cleanup = waitForUnmount(point, tool, token, id, cleanup, exited, lost, h)
	}
	input.Close()
	output.Close()
	cmd.Process.Signal(syscall.SIGTERM)

	select {
	case <-exited:
	case <-time.After(2 * time.Second):
		cmd.Process.Kill()
		<-exited
	}
	// 取消可能与挂载发布同时发生，子进程退出后再核对一次。
	current, err := mounted(point)
	if err != nil || current.id != "" {
		return errors.Join(cause, cleanup, err, fmt.Errorf("待处理 %q，请核实卷来源和占用，手动正常卸载，勿清空目录", point))
	}
	if id != "" && cleanup == nil {
		fmt.Fprintf(os.Stderr, "已卸载 %q\n", point)
	}
	return errors.Join(cause, cleanup)
}

func monitor(ctx context.Context, point, token string, exited, lost <-chan error, h *Handle, check func(context.Context) error) (string, error) {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	timeout := time.After(15 * time.Second)
	var id string
	ready := false
	var nextProbe time.Time
	for {
		select {
		case <-ctx.Done():
			return id, nil
		case <-timeout:
			return id, errors.New("SSHFS 就绪超时")
		case err := <-exited:
			if ready && err == nil {
				if v, e := mounted(point); e == nil && v.id == "" {
					return id, nil
				}
			}
			return id, errors.Join(errors.New("SSHFS 提前退出"), err)
		case err := <-lost:
			if ready {
				if v, e := mounted(point); e == nil && v.id == "" {
					return id, nil
				}
			}
			return id, errors.Join(errors.New("SFTP 流失联或 SSHFS 管道关闭"), err)
		case <-ticker.C:
			v, err := mounted(point)
			if err != nil {
				return id, err
			}
			if v.id == "" {
				if ready {
					return id, nil
				}
				continue
			}
			if v.source != token || id != "" && v.id != id {
				return id, errors.New("挂载归属不符，停止访问")
			}
			id = v.id
			if !v.safe {
				return id, errors.New("无法确认 SSHFS 类型或只读、nosuid、nodev、noexec 限制")
			}
			if ready && time.Now().Before(nextProbe) {
				continue
			}
			if err := probeRoot(ctx, point, check); err != nil {
				if ctx.Err() != nil {
					return id, nil
				}
				return id, err
			}
			nextProbe = time.Now().Add(5 * time.Second)
			again, err := mounted(point)
			if err != nil || again != v {
				return id, errors.Join(errors.New("探测期间挂载发生变化"), err)
			}
			if ready {
				continue
			}
			h.set(Ready, nil)
			ready = true
			timeout = nil
			ticker.Reset(time.Second)
			fmt.Fprintf(os.Stderr, "%s 只读就绪 %q\n", backend, point)
		}
	}
}

func detach(point, tool, token, id string) error {
	current, err := mounted(point)
	if err != nil || current.id == "" {
		return err
	}
	if current.source != token || id != "" && current.id != id {
		return errors.New("无法确认挂载归属，跳过卸载")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	args := []string{point}
	if runtime.GOOS == "linux" {
		args = []string{"-u", point}
	}
	if data, err := exec.CommandContext(ctx, tool, args...).CombinedOutput(); err != nil {
		return fmt.Errorf("正常卸载失败: %w %s", err, data)
	}
	return nil
}

// 只观察原卷，避免对后来挂上的卷重试卸载。
func waitForUnmount(point, tool, token, id string, failure error, exited, lost <-chan error, h *Handle) error {
	h.set(Busy, failure)
	fmt.Fprintf(os.Stderr, "待处理 %q，请释放占用并手动正常卸载，保留前台连接。%v\n", point, failure)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		v, err := mounted(point)
		if err != nil {
			return errors.Join(failure, err)
		}
		if v.id == "" {
			return nil
		}
		if v.id != id || v.source != token {
			return failure
		}
		select {
		case <-h.retry:
			h.set(Stopping, nil)
			failure = detach(point, tool, token, id)
			if failure == nil {
				return nil
			}
			h.set(Busy, failure)
			continue
		case <-ticker.C:
			continue
		case <-exited:
		case <-lost:
		}
		v, err = mounted(point)
		if err == nil && v.id == "" {
			return nil
		}
		return errors.Join(failure, err, errors.New("等待卸载期间连接已结束"))
	}
}

// -d 只查询挂载根本身，避免就绪探测枚举整个工作区。
func probeRoot(ctx context.Context, point string, check func(context.Context) error) error {
	probe, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		if check != nil {
			if err := check(probe); err != nil {
				result <- err
				return
			}
		}
		result <- exec.CommandContext(probe, "/bin/ls", "-ld", point).Run()
	}()
	select {
	case err := <-result:
		if err != nil {
			return fmt.Errorf("挂载根或源端授权检查失败: %w", err)
		}
		return nil
	case <-probe.Done():
		return fmt.Errorf("挂载探测中断: %w", probe.Err())
	}
}
