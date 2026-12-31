//go:build !darwin && !linux

package app

import (
	"errors"
	"net"
)

func bindLAN(int, net.Interface, bool) error {
	return errors.New("当前平台无法绑定 LAN 网卡")
}
