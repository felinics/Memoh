//go:build windows

package owneripc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/felinics/memoh/v2/daemon/internal/statelock"
	"github.com/felinics/memoh/v2/daemon/internal/trustedpath"
)

const (
	pipeBufferBytes     = 16 << 10
	pipeDefaultTimeout  = 5000
	pipeMaxInstances    = 64
	pipeWaitSliceMillis = 100
	waitObject0         = windows.WAIT_OBJECT_0
	waitTimeoutStatus   = uint32(windows.WAIT_TIMEOUT)
)

var (
	modKernel32                     = windows.NewLazySystemDLL("kernel32.dll")
	procGetNamedPipeClientProcessID = modKernel32.NewProc("GetNamedPipeClientProcessId")
	procGetNamedPipeServerProcessID = modKernel32.NewProc("GetNamedPipeServerProcessId")
	procWaitNamedPipeW              = modKernel32.NewProc("WaitNamedPipeW")
)

type pipeAddr string

type windowsPipeListener struct {
	pipeName   string
	selfSID    *windows.SID
	selfSIDStr string
	validator  func(Peer) error
	closeEvent windows.Handle

	mu         sync.Mutex
	closed     bool
	nextHandle windows.Handle
}

type windowsPipeConn struct {
	handle windows.Handle
	addr   pipeAddr

	mu            sync.Mutex
	closed        bool
	readDeadline  time.Time
	writeDeadline time.Time
}

func (a pipeAddr) Network() string { return TransportNamedPipe }
func (a pipeAddr) String() string  { return string(a) }

func (l *windowsPipeListener) Accept() (net.Conn, error) {
	for {
		handle, err := l.takeOrCreateInstance()
		if err != nil {
			return nil, err
		}
		if connectErr := l.waitForClient(handle); connectErr != nil {
			_ = windows.CloseHandle(handle)
			if l.isClosed() {
				return nil, net.ErrClosed
			}
			continue
		}
		peer, peerErr := l.verifyClient(handle)
		if peerErr != nil {
			_ = windows.DisconnectNamedPipe(handle)
			_ = windows.CloseHandle(handle)
			continue
		}
		return &peerConn{
			Conn: newWindowsPipeConn(handle, l.pipeName),
			peer: peer,
		}, nil
	}
}

func (l *windowsPipeListener) Close() error {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil
	}
	l.closed = true
	pending := l.nextHandle
	l.nextHandle = windows.InvalidHandle
	ev := l.closeEvent
	l.mu.Unlock()

	_ = windows.SetEvent(ev)
	if pending != windows.InvalidHandle {
		_ = windows.CloseHandle(pending)
	}
	_ = windows.CloseHandle(ev)
	return nil
}

func (l *windowsPipeListener) Addr() net.Addr {
	return pipeAddr(l.pipeName)
}

func (l *windowsPipeListener) isClosed() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.closed
}

func (l *windowsPipeListener) takeOrCreateInstance() (windows.Handle, error) {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return windows.InvalidHandle, net.ErrClosed
	}
	h := l.nextHandle
	l.nextHandle = windows.InvalidHandle
	l.mu.Unlock()
	if h != windows.InvalidHandle {
		return h, nil
	}
	return createNamedPipeInstance(l.pipeName, l.selfSIDStr, false)
}

func (l *windowsPipeListener) waitForClient(handle windows.Handle) error {
	ioEvent, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return err
	}
	defer func() { _ = windows.CloseHandle(ioEvent) }()
	ov := windows.Overlapped{HEvent: ioEvent}
	err = windows.ConnectNamedPipe(handle, &ov)
	if err == nil || errors.Is(err, windows.ERROR_PIPE_CONNECTED) {
		return nil
	}
	if !errors.Is(err, windows.ERROR_IO_PENDING) {
		return err
	}
	events := []windows.Handle{ioEvent, l.closeEvent}
	status, waitErr := windows.WaitForMultipleObjects(events, false, windows.INFINITE)
	if waitErr != nil || status != waitObject0 {
		_ = windows.CancelIoEx(handle, &ov)
		return net.ErrClosed
	}
	var transferred uint32
	return windows.GetOverlappedResult(handle, &ov, &transferred, false)
}

func (l *windowsPipeListener) verifyClient(handle windows.Handle) (Peer, error) {
	clientPID, err := namedPipeClientPID(handle)
	if err != nil || clientPID == 0 {
		return Peer{}, ErrPeerRejected
	}
	if err = verifyProcessSID(clientPID, l.selfSID); err != nil {
		return Peer{}, ErrPeerRejected
	}
	peer := Peer{
		PID: int(clientPID),
		SID: l.selfSIDStr,
	}
	if l.validator != nil && l.validator(peer) != nil {
		return Peer{}, ErrPeerRejected
	}
	return peer, nil
}

func newWindowsPipeConn(handle windows.Handle, name string) *windowsPipeConn {
	return &windowsPipeConn{
		handle: handle,
		addr:   pipeAddr(name),
	}
}

func (c *windowsPipeConn) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	n, err := c.doOverlapped(false, p)
	if errors.Is(err, windows.ERROR_BROKEN_PIPE) || errors.Is(err, windows.ERROR_NO_DATA) {
		return n, io.EOF
	}
	return n, err
}

func (c *windowsPipeConn) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	return c.doOverlapped(true, p)
}

func (c *windowsPipeConn) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	h := c.handle
	c.mu.Unlock()
	_ = windows.CancelIoEx(h, nil)
	return windows.CloseHandle(h)
}

func (c *windowsPipeConn) LocalAddr() net.Addr  { return c.addr }
func (c *windowsPipeConn) RemoteAddr() net.Addr { return c.addr }

func (c *windowsPipeConn) SetDeadline(t time.Time) error {
	c.mu.Lock()
	c.readDeadline = t
	c.writeDeadline = t
	c.mu.Unlock()
	return nil
}

func (c *windowsPipeConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.readDeadline = t
	c.mu.Unlock()
	return nil
}

func (c *windowsPipeConn) SetWriteDeadline(t time.Time) error {
	c.mu.Lock()
	c.writeDeadline = t
	c.mu.Unlock()
	return nil
}

func (c *windowsPipeConn) doOverlapped(isWrite bool, buf []byte) (int, error) {
	deadline, closed := c.ioState(isWrite)
	if closed {
		return 0, net.ErrClosed
	}
	if !deadline.IsZero() && !time.Now().Before(deadline) {
		return 0, os.ErrDeadlineExceeded
	}
	ev, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = windows.CloseHandle(ev) }()
	ov := windows.Overlapped{HEvent: ev}
	var done uint32
	if isWrite {
		err = windows.WriteFile(c.handle, buf, &done, &ov)
	} else {
		err = windows.ReadFile(c.handle, buf, &done, &ov)
	}
	if err == nil {
		return int(done), nil
	}
	if !errors.Is(err, windows.ERROR_IO_PENDING) {
		return int(done), err
	}
	return c.finishOverlapped(&ov, ev, deadline)
}

func (c *windowsPipeConn) ioState(isWrite bool) (time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if isWrite {
		return c.writeDeadline, c.closed
	}
	return c.readDeadline, c.closed
}

func (c *windowsPipeConn) finishOverlapped(ov *windows.Overlapped, ev windows.Handle, deadline time.Time) (int, error) {
	waitMillis := uint32(windows.INFINITE)
	if !deadline.IsZero() {
		rem := time.Until(deadline)
		if rem <= 0 {
			_ = windows.CancelIoEx(c.handle, ov)
			return 0, os.ErrDeadlineExceeded
		}
		waitMillis = durationToWaitMillis(rem)
	}
	status, waitErr := windows.WaitForSingleObject(ev, waitMillis)
	if waitErr != nil {
		_ = windows.CancelIoEx(c.handle, ov)
		return 0, waitErr
	}
	if status == waitTimeoutStatus {
		_ = windows.CancelIoEx(c.handle, ov)
		return 0, os.ErrDeadlineExceeded
	}
	var done uint32
	if resErr := windows.GetOverlappedResult(c.handle, ov, &done, false); resErr != nil {
		return int(done), resErr
	}
	return int(done), nil
}

func durationToWaitMillis(d time.Duration) uint32 {
	ms := d.Milliseconds()
	if ms <= 0 {
		return 1
	}
	const maxWaitMillis = int64(math.MaxUint32 - 1)
	if ms >= maxWaitMillis {
		return math.MaxUint32 - 1
	}
	return uint32(ms)
}

func listenPlatform(cfg ServerConfig) (*platformListener, error) {
	if _, err := ensureRuntimeDir(cfg.ServiceDir); err != nil {
		return nil, err
	}
	selfSID, sidStr, err := currentUserSID()
	if err != nil {
		return nil, err
	}
	pipeName := DefaultWindowsPipeName(sidStr)
	firstHandle, err := createNamedPipeInstance(pipeName, sidStr, true)
	if err != nil {
		return nil, err
	}
	closeEv, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		_ = windows.CloseHandle(firstHandle)
		return nil, err
	}
	ln := &windowsPipeListener{
		pipeName:   pipeName,
		selfSID:    selfSID,
		selfSIDStr: sidStr,
		validator:  cfg.PeerValidator,
		closeEvent: closeEv,
		nextHandle: firstHandle,
	}
	return &platformListener{
		listener:  ln,
		transport: TransportNamedPipe,
		address:   pipeName,
		cleanup:   ln.Close,
	}, nil
}

func dialEndpoint(ctx context.Context, rec EndpointRecord, timeout time.Duration) (net.Conn, error) {
	selfSID, sidStr, err := currentUserSID()
	if err != nil {
		return nil, ErrPeerRejected
	}
	if rec.Transport != TransportNamedPipe || rec.Address != DefaultWindowsPipeName(sidStr) {
		return nil, ErrPeerRejected
	}
	handle, err := openWindowsPipe(ctx, rec.Address, timeout)
	if err != nil {
		return nil, err
	}
	if verifyErr := verifyWindowsServerPipe(handle, selfSID, rec.PID); verifyErr != nil {
		_ = windows.CloseHandle(handle)
		return nil, verifyErr
	}
	return newWindowsPipeConn(handle, rec.Address), nil
}

func openWindowsPipe(ctx context.Context, pipeName string, timeout time.Duration) (windows.Handle, error) {
	namePtr, err := windows.UTF16PtrFromString(pipeName)
	if err != nil {
		return windows.InvalidHandle, ErrPeerRejected
	}
	deadline := time.Now().Add(timeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	const openFlags = windows.FILE_FLAG_OVERLAPPED | windows.SECURITY_SQOS_PRESENT | windows.SECURITY_IDENTIFICATION
	for {
		handle, createErr := windows.CreateFile(
			namePtr,
			windows.GENERIC_READ|windows.GENERIC_WRITE,
			0,
			nil,
			windows.OPEN_EXISTING,
			openFlags,
			0,
		)
		if createErr == nil {
			return handle, nil
		}
		if !errors.Is(createErr, windows.ERROR_PIPE_BUSY) {
			return windows.InvalidHandle, ErrDaemonUnavailable
		}
		if ctx.Err() != nil || !time.Now().Before(deadline) {
			return windows.InvalidHandle, ErrDaemonUnavailable
		}
		_ = waitNamedPipe(namePtr, pipeWaitSliceMillis)
	}
}

func verifyWindowsServerPipe(handle windows.Handle, selfSID *windows.SID, expectedPID int) error {
	sd, err := windows.GetSecurityInfo(handle, windows.SE_KERNEL_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return ErrPeerRejected
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil || !owner.Equals(selfSID) {
		return ErrPeerRejected
	}
	serverPID, err := namedPipeServerPID(handle)
	if err != nil || serverPID == 0 || int(serverPID) != expectedPID {
		return ErrPeerRejected
	}
	return verifyProcessSID(serverPID, selfSID)
}

func createNamedPipeInstance(pipeName, sidStr string, first bool) (windows.Handle, error) {
	namePtr, err := windows.UTF16PtrFromString(pipeName)
	if err != nil {
		return windows.InvalidHandle, err
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;GA;;;" + sidStr + ")")
	if err != nil {
		return windows.InvalidHandle, fmt.Errorf("build pipe security descriptor: %w", err)
	}
	sa := windows.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		SecurityDescriptor: sd,
	}
	openMode := uint32(windows.PIPE_ACCESS_DUPLEX | windows.FILE_FLAG_OVERLAPPED)
	if first {
		openMode |= windows.FILE_FLAG_FIRST_PIPE_INSTANCE
	}
	const pipeMode = windows.PIPE_TYPE_BYTE | windows.PIPE_READMODE_BYTE | windows.PIPE_WAIT | windows.PIPE_REJECT_REMOTE_CLIENTS
	handle, err := windows.CreateNamedPipe(
		namePtr,
		openMode,
		pipeMode,
		pipeMaxInstances,
		pipeBufferBytes,
		pipeBufferBytes,
		pipeDefaultTimeout,
		&sa,
	)
	if err != nil {
		return windows.InvalidHandle, fmt.Errorf("create named pipe: %w", err)
	}
	return handle, nil
}

func currentUserSID() (*windows.SID, string, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil || user == nil || user.User.Sid == nil {
		return nil, "", ErrPeerRejected
	}
	return user.User.Sid, user.User.Sid.String(), nil
}

func verifyProcessSID(pid uint32, want *windows.SID) error {
	proc, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return ErrPeerRejected
	}
	defer func() { _ = windows.CloseHandle(proc) }()
	var tok windows.Token
	if err = windows.OpenProcessToken(proc, windows.TOKEN_QUERY, &tok); err != nil {
		return ErrPeerRejected
	}
	defer func() { _ = tok.Close() }()
	user, err := tok.GetTokenUser()
	if err != nil || user == nil || user.User.Sid == nil || !user.User.Sid.Equals(want) {
		return ErrPeerRejected
	}
	return nil
}

func namedPipeClientPID(handle windows.Handle) (uint32, error) {
	var pid uint32
	r1, _, callErr := procGetNamedPipeClientProcessID.Call(
		uintptr(handle),
		uintptr(unsafe.Pointer(&pid)), //nolint:gosec // G103: Win32 GetNamedPipeClientProcessId writes uint32 PID to out-pointer.
	)
	if r1 == 0 {
		return 0, callErr
	}
	return pid, nil
}

func namedPipeServerPID(handle windows.Handle) (uint32, error) {
	var pid uint32
	r1, _, callErr := procGetNamedPipeServerProcessID.Call(
		uintptr(handle),
		uintptr(unsafe.Pointer(&pid)), //nolint:gosec // G103: Win32 GetNamedPipeServerProcessId writes uint32 PID to out-pointer.
	)
	if r1 == 0 {
		return 0, callErr
	}
	return pid, nil
}

func waitNamedPipe(namePtr *uint16, timeoutMillis uint32) error {
	r1, _, callErr := procWaitNamedPipeW.Call(
		uintptr(unsafe.Pointer(namePtr)), //nolint:gosec // G103: Win32 WaitNamedPipeW reads NUL-terminated UTF-16 pipe name.
		uintptr(timeoutMillis),
	)
	if r1 == 0 {
		return callErr
	}
	return nil
}

func ensurePrivateDir(dir string) error {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return ErrPeerRejected
	}
	if _, err := os.Lstat(dir); err == nil {
		return verifyPrivateDir(dir)
	} else if !errors.Is(err, os.ErrNotExist) {
		return ErrPeerRejected
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create private directory: %w", err)
	}
	return verifyPrivateDir(dir)
}

func verifyPrivateDir(dir string) error {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return ErrPeerRejected
	}
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return os.ErrNotExist
	}
	if err != nil {
		return ErrPeerRejected
	}
	if !info.IsDir() || !trustedpath.TrustedOwnedDirectory(dir) || !statelock.PrivateToUser(dir, info) {
		return ErrPeerRejected
	}
	return nil
}
