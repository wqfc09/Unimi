//go:build linux || darwin

package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/wqfc09/unimi/internal/app"
)

type nodeSource struct{ app.NodeDirectory }

func (node nodeSource) run(ctx context.Context, flags *flag.FlagSet, local, sshfs string, out io.Writer) error {
	action := flags.Arg(0)
	switch {
	case action == "mount" && flags.NArg() == 2 && local == "" && sshfs != "":
		return node.Mount(ctx, sshfs, flags.Arg(1)).Wait()
	case action == "list" && flags.NArg() == 2 && local == "" && sshfs == "":
		items, err := node.List(ctx, flags.Arg(1))
		if err != nil {
			return err
		}
		for _, item := range items {
			kind := "file"
			if item.IsDir {
				kind = "dir"
			}
			if _, err := fmt.Fprintf(out, "%s\t%d\t%q\n", kind, item.Size, item.Name); err != nil {
				return err
			}
		}
		return nil
	case action == "get" && flags.NArg() == 3 && filepath.IsAbs(local) && sshfs == "":
		root, err := os.OpenRoot(local)
		if err != nil {
			return err
		}
		defer root.Close()
		return node.Get(ctx, flags.Arg(1), root, flags.Arg(2))
	default:
		return fmt.Errorf("工作区只支持 list 目录、-root 本机目录 get 源 目标 或 -sshfs 程序 mount 空目录")
	}
}
