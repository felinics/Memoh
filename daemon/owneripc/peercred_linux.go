//go:build linux

package owneripc

import (
	"net"

	"golang.org/x/sys/unix"
)

func peerCredentials(conn net.Conn) (Peer, error) {
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return Peer{}, ErrPeerRejected
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return Peer{}, ErrPeerRejected
	}
	var (
		ucred   *unix.Ucred
		credErr error
	)
	if ctrlErr := raw.Control(func(fd uintptr) {
		ucred, credErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); ctrlErr != nil {
		return Peer{}, ErrPeerRejected
	}
	if credErr != nil || ucred == nil || ucred.Pid <= 0 {
		return Peer{}, ErrPeerRejected
	}
	return Peer{
		UID: int(ucred.Uid),
		PID: int(ucred.Pid),
	}, nil
}
