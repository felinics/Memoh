//go:build darwin

package owneripc

import (
	"net"

	"golang.org/x/sys/unix"
)

const darwinXucredVersion uint32 = 0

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
		xucred  *unix.Xucred
		pid     int
		credErr error
		pidErr  error
	)
	if ctrlErr := raw.Control(func(fd uintptr) {
		xucred, credErr = unix.GetsockoptXucred(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
		if credErr == nil {
			pid, pidErr = unix.GetsockoptInt(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERPID)
		}
	}); ctrlErr != nil {
		return Peer{}, ErrPeerRejected
	}
	if credErr != nil || pidErr != nil || xucred == nil || xucred.Version != darwinXucredVersion || pid <= 0 {
		return Peer{}, ErrPeerRejected
	}
	return Peer{
		UID: int(xucred.Uid),
		PID: pid,
	}, nil
}
