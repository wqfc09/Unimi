//go:build !darwin && !linux

package exec

import (
	"context"
	"github.com/wqfc09/unimi/core/contract/errs"
)

const platformSupported = false

func execute(context.Context, RunInput, string, []string, []string, *session, <-chan struct{}, <-chan struct{}) (int, error) {
	return -1, errs.New(errs.Precondition, "unsupported_platform", "本机执行目前只支持 macOS 与 Linux")
}
