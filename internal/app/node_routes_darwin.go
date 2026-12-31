package app

import (
	"net"

	"golang.org/x/sys/unix"
)

func bindLAN(fd int, nic net.Interface, v6 bool) error {
	if v6 {
		return unix.SetsockoptInt(fd, unix.IPPROTO_IPV6, unix.IPV6_BOUND_IF, nic.Index)
	}
	return unix.SetsockoptInt(fd, unix.IPPROTO_IP, unix.IP_BOUND_IF, nic.Index)
}
