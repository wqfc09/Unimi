package wslhelper

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
)

const importsName = "wsl-imports"

func validImportID(id string) bool {
	if len(id) != len("imp_")+32 || id[:len("imp_")] != "imp_" {
		return false
	}
	_, err := hex.DecodeString(id[len("imp_"):])
	return err == nil
}

// Receive 先在私有目录中校验整份归档，再发布一个全新的工作副本。
func Receive(ctx context.Context, home string, input io.Reader) (ImportReceipt, error) {
	parent, err := storeDirectory(home, true)
	if err != nil {
		return ImportReceipt{}, err
	}
	return receiveInStore(ctx, parent, input)
}

func receiveInStore(ctx context.Context, parent string, input io.Reader) (ImportReceipt, error) {
	stage, err := os.MkdirTemp(parent, ".receiving-")
	if err != nil {
		return ImportReceipt{}, err
	}
	defer os.RemoveAll(stage)
	workspace := filepath.Join(stage, "workspace")
	if err := extractWire(ctx, input, workspace); err != nil {
		return ImportReceipt{}, err
	}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return ImportReceipt{}, err
	}
	id := "imp_" + hex.EncodeToString(random[:])
	published := filepath.Join(parent, id)
	if err := os.Mkdir(published, 0700); err != nil {
		return ImportReceipt{}, err
	}
	if err := os.Rename(workspace, filepath.Join(published, "workspace")); err != nil {
		_ = os.Remove(published)
		return ImportReceipt{}, err
	}
	return ImportReceipt{ID: id, Workspace: filepath.Join(published, "workspace")}, nil
}

// Workspace 获取本 Home 下一个已发布的导入副本。
func Workspace(home, id string) (string, error) {
	if !validImportID(id) {
		return "", errors.New("工作副本导入编号无效")
	}
	parent, err := storeDirectory(home, false)
	if err != nil {
		return "", err
	}
	result := filepath.Join(parent, id, "workspace")
	for _, name := range []string{filepath.Dir(result), result} {
		if err := privateDirectory(name); err != nil {
			return "", err
		}
	}
	if err := requireLinuxFilesystem(result); err != nil {
		return "", err
	}
	return result, nil
}
