package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	role "github.com/wqfc09/unimi/core/contract/roles/runtime"
	sandboxrole "github.com/wqfc09/unimi/core/contract/roles/sandbox"
	agentenv "github.com/wqfc09/unimi/plugins/runtime-agent-env"
)

// probePackage 在无外网授权的真实沙箱中读取 T3 能力，不创建 SDK 会话或访问模型。
func (a *agentExecution) probePackage(ctx context.Context, parent string) (_ role.Info, resultErr error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	root, err := os.MkdirTemp(parent, "agent-probe-")
	if err != nil {
		return role.Info{}, err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return role.Info{}, err
	}
	environment, removeEnvironment, err := agentenv.PrepareProbeEnvironment(root)
	var handle sandboxrole.Handle
	defer func() {
		a.mu.Lock()
		if cached, ok := a.clients[root]; ok {
			_ = cached.client.Close()
			delete(a.clients, root)
		}
		a.mu.Unlock()
		if handle.ID != "" {
			cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
			defer stop()
			if err := a.stopTree(cleanup, handle); err != nil {
				resultErr = errors.Join(resultErr, agentExecutionUnknown(err, "预检进程停止未确认，保留私有诊断目录："+root))
				return
			}
			if err := a.backend.CloseHandle(cleanup, handle); err != nil {
				resultErr = errors.Join(resultErr, agentExecutionUnknown(err, "预检监督器回收未确认，保留私有诊断目录："+root))
				return
			}
			if err := os.RemoveAll(filepath.Dir(handle.Socket)); err != nil {
				resultErr = errors.Join(resultErr, err)
			}
		}
		resultErr = errors.Join(resultErr, removeEnvironment())
	}()
	if err != nil {
		return role.Info{}, err
	}
	workdir := filepath.Join(root, "work")
	if err := os.Mkdir(workdir, 0700); err != nil {
		return role.Info{}, err
	}
	view, environmentVariables, err := a.launchView(workdir, environment)
	if err != nil {
		return role.Info{}, err
	}
	handle, err = a.backend.Create(ctx, sandboxrole.Spec{View: view, Network: sandboxrole.NetSpec{Policy: "unimi_only"}, Limits: a.config.Limits})
	if err != nil {
		return role.Info{}, err
	}
	if _, err := a.backend.Start(ctx, handle, []string{a.config.NodeBinary, a.config.Entry}, environmentVariables); err != nil {
		return role.Info{}, err
	}
	client, err := a.connect(ctx, root, handle, "approval-required")
	if err != nil {
		return role.Info{}, err
	}
	info := client.Info()
	if info.Name != "runtime-t3" {
		return role.Info{}, errs.New(errs.Precondition, "runtime_package_mismatch", "环境包没有返回固定 T3 运行时")
	}
	return info, nil
}
