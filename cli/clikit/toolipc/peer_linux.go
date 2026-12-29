//go:build linux

package toolipc

import "golang.org/x/sys/unix"

func socketPID(fd int) int {
	cred, err := unix.GetsockoptUcred(fd, unix.SOL_SOCKET, unix.SO_PEERCRED)
	if err != nil || int(cred.Uid) != unix.Geteuid() {
		return 0
	}
	return int(cred.Pid)
}
