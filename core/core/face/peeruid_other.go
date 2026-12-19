//go:build !darwin && !linux

package face

import (
	"errors"
	"net"
)

// peerUID 在未实现的平台上一律拒绝，管理面因此不可用而不是放行。
func peerUID(*net.UnixConn) (int, error) {
	return 0, errors.New("unix peer credentials unsupported on this platform")
}
