package app

import (
	"net"

	"golang.org/x/sys/unix"
)

func bindLAN(fd int, nic net.Interface, _ bool) error {
	return unix.BindToDevice(fd, nic.Name)
}
