//go:build !linux && !darwin

package main

import (
	"context"
	"errors"
	"flag"
	"io"
)

type nodeSource struct{ Home, Node, Workspace string }

func (nodeSource) run(context.Context, *flag.FlagSet, string, string, io.Writer) error {
	return errors.New("节点工作区需要 Linux、WSL2 或 macOS 本机服务")
}
