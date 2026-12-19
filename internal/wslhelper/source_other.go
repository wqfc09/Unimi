//go:build !windows

package wslhelper

import (
	"errors"
	"io/fs"
)

type Source struct{}

func OpenSource(string) (*Source, error) {
	return nil, errors.New("导入 Windows 源需要 Windows Helper")
}
func (*Source) Open(string) (fs.File, error) { return nil, fs.ErrInvalid }
func (*Source) Close() error                 { return nil }
