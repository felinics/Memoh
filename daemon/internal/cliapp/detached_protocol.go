package cliapp

import (
	"bufio"
	"context"
	json "encoding/json/v2"
	"errors"
	"io"
	"net"
	"sync"
	"time"

	"github.com/felinics/memoh/v2/daemon/internal/selfupdate"
)

const (
	detachedHandshakeTimeout = 10 * time.Second
	maxHandshakeMsgBytes     = 4 << 10
	controlSocketTimeout     = 3 * time.Second
	maxControlMsgBytes       = 2 << 10
	stopWaitTimeout          = 10 * time.Second
	stopPollInterval         = 50 * time.Millisecond

	handshakeTypeReady  = "ready"
	handshakeTypeCommit = "commit"
	handshakeTypeAck    = "ack"
	handshakeTypeAbort  = "abort"

	activationKindUpdateTarget   = "update_target"
	activationKindUpdateRollback = "update_rollback"

	controlCmdInspect = "inspect"
	controlCmdStop    = "stop"

	controlErrInstanceMismatch   = "instance_mismatch"
	controlErrUnsupportedCommand = "unsupported_command"
	controlErrForegroundManaged  = "foreground_managed_externally"
	controlErrLockLost           = "lock_lost"

	instanceStateRunning  instanceCheckState = "running"
	instanceStateStopped  instanceCheckState = "stopped"
	instanceStateStarting instanceCheckState = "starting"
	instanceStateStopping instanceCheckState = "stopping"
	instanceStateUnknown  instanceCheckState = "unknown"
)

const (
	lockProbeFree lockProbeState = iota
	lockProbeHeld
	lockProbeError
)

var (
	errHandshakeAckLost   = errors.New("detached daemon startup confirmation was lost")
	errHandshakeAborted   = errors.New("detached daemon aborted before local ready")
	errIdentityMismatch   = errors.New("running process identity does not match recorded daemon instance")
	errControlUnreachable = errors.New("daemon control socket is unavailable or unresponsive")
	errStopTimeout        = errors.New("timed out waiting for detached daemon to exit and release its workspace lock")
)

type lockProbeState int

type instanceCheckState string

type handshakeMessage struct {
	Type           string `json:"type"`
	InstanceID     string `json:"instance_id"`
	PID            int    `json:"pid,omitzero"`
	StartTicks     int64  `json:"start_ticks,omitzero"`
	TransactionID  string `json:"transaction_id,omitzero"`
	ActivationKind string `json:"activation_kind,omitzero"`
	Error          string `json:"error,omitzero"`
}

type detachedCommitMsg struct {
	TransactionID  string
	ActivationKind string
}

type controlRequest struct {
	Command    string `json:"command"`
	InstanceID string `json:"instance_id"`
}

type controlResponse struct {
	OK           bool         `json:"ok"`
	InstanceID   string       `json:"instance_id,omitzero"`
	Mode         hostingMode  `json:"mode,omitzero"`
	PID          int          `json:"pid,omitzero"`
	StateDir     string       `json:"state_dir,omitzero"`
	UpdatePolicy updatePolicy `json:"update_policy,omitzero"`
	Error        string       `json:"error,omitzero"`
}

type peerCredentials struct {
	uid int
	pid int
}

type liveProcessInfo struct {
	alive      bool
	uid        int
	pid        int
	startTicks int64
	exeDev     uint64
	exeIno     uint64
}

type controlServerConfig struct {
	listener     net.Listener
	instanceID   string
	mode         hostingMode
	pid          int
	uid          int
	stateDir     string
	updatePolicy updatePolicy
	lockHeld     func() bool
	peerCred     func(net.Conn) (peerCredentials, error)
	onStop       func()
}

type controlServer struct {
	cfg    controlServerConfig
	mu     sync.Mutex
	closed bool
	wg     sync.WaitGroup
}

func startControlServer(cfg controlServerConfig) *controlServer {
	s := &controlServer{cfg: cfg}
	s.wg.Add(1)
	go s.acceptLoop()
	return s
}

func (s *controlServer) close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.mu.Unlock()
	if s.cfg.listener != nil {
		_ = s.cfg.listener.Close()
	}
	s.wg.Wait()
}

func (s *controlServer) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.cfg.listener.Accept()
		if err != nil {
			return
		}
		s.wg.Go(func() {
			s.handleConn(conn)
		})
	}
}

func (s *controlServer) handleConn(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(controlSocketTimeout))
	if s.cfg.peerCred == nil {
		return
	}
	cred, err := s.cfg.peerCred(conn)
	if err != nil || cred.uid != s.cfg.uid || cred.pid <= 0 {
		return
	}
	var req controlRequest
	if err = readJSONLine(conn, maxControlMsgBytes, &req); err != nil {
		return
	}
	resp, triggerStop := s.dispatch(req)
	_ = writeJSONLine(conn, resp)
	if triggerStop && s.cfg.onStop != nil {
		s.cfg.onStop()
	}
}

func (s *controlServer) dispatch(req controlRequest) (controlResponse, bool) {
	if req.InstanceID != s.cfg.instanceID {
		return controlResponse{OK: false, Error: controlErrInstanceMismatch}, false
	}
	if s.cfg.lockHeld != nil && !s.cfg.lockHeld() {
		return controlResponse{OK: false, Error: controlErrLockLost}, false
	}
	switch req.Command {
	case controlCmdInspect:
		return controlResponse{
			OK:           true,
			InstanceID:   s.cfg.instanceID,
			Mode:         s.cfg.mode,
			PID:          s.cfg.pid,
			StateDir:     s.cfg.stateDir,
			UpdatePolicy: s.cfg.updatePolicy,
		}, false
	case controlCmdStop:
		if s.cfg.mode != hostingModeDetached {
			return controlResponse{OK: false, Error: controlErrForegroundManaged}, false
		}
		return controlResponse{
			OK:         true,
			InstanceID: s.cfg.instanceID,
			Mode:       s.cfg.mode,
			PID:        s.cfg.pid,
			StateDir:   s.cfg.stateDir,
		}, true
	default:
		return controlResponse{OK: false, Error: controlErrUnsupportedCommand}, false
	}
}

func callControlConn(conn net.Conn, expectedUID, expectedPID int, peerCred func(net.Conn) (peerCredentials, error), req controlRequest) (controlResponse, error) {
	if conn == nil || peerCred == nil {
		return controlResponse{}, errControlUnreachable
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(controlSocketTimeout))
	cred, err := peerCred(conn)
	if err != nil || cred.uid != expectedUID || cred.pid != expectedPID {
		return controlResponse{}, errIdentityMismatch
	}
	if err = writeJSONLine(conn, req); err != nil {
		return controlResponse{}, errControlUnreachable
	}
	var resp controlResponse
	if err = readJSONLine(conn, maxControlMsgBytes, &resp); err != nil {
		return controlResponse{}, errControlUnreachable
	}
	return resp, nil
}

func validDetachedCommit(commit detachedCommitMsg) bool {
	switch commit.ActivationKind {
	case "":
		return commit.TransactionID == ""
	case activationKindUpdateTarget, activationKindUpdateRollback:
		return selfupdate.ValidTransactionID(commit.TransactionID)
	default:
		return false
	}
}

func runParentHandshake(
	ctx context.Context,
	conn net.Conn,
	instanceID string,
	expectedPID int,
	verifyReady func(handshakeMessage) error,
	onBeforeCommit func() error,
) error {
	return runParentHandshakeWithCommit(ctx, conn, instanceID, expectedPID, detachedCommitMsg{}, verifyReady, onBeforeCommit)
}

func runParentHandshakeWithCommit(
	ctx context.Context,
	conn net.Conn,
	instanceID string,
	expectedPID int,
	commit detachedCommitMsg,
	verifyReady func(handshakeMessage) error,
	onBeforeCommit func() error,
) error {
	if !validDetachedCommit(commit) {
		return errHandshakeAborted
	}
	_ = conn.SetDeadline(handshakeDeadline(ctx, detachedHandshakeTimeout))

	var ready handshakeMessage
	if err := readJSONLine(conn, maxHandshakeMsgBytes, &ready); err != nil || !validReadyHandshake(ready, instanceID, expectedPID) {
		_ = writeJSONLine(conn, handshakeMessage{Type: handshakeTypeAbort, InstanceID: instanceID})
		return errHandshakeAborted
	}
	if verifyReady != nil {
		if err := verifyReady(ready); err != nil {
			_ = writeJSONLine(conn, handshakeMessage{Type: handshakeTypeAbort, InstanceID: instanceID})
			return err
		}
	}
	if onBeforeCommit != nil {
		if err := onBeforeCommit(); err != nil {
			_ = writeJSONLine(conn, handshakeMessage{Type: handshakeTypeAbort, InstanceID: instanceID})
			return err
		}
	}
	if err := writeJSONLine(conn, handshakeMessage{
		Type:           handshakeTypeCommit,
		InstanceID:     instanceID,
		TransactionID:  commit.TransactionID,
		ActivationKind: commit.ActivationKind,
	}); err != nil {
		return errHandshakeAckLost
	}
	var ack handshakeMessage
	if err := readJSONLine(conn, maxHandshakeMsgBytes, &ack); err != nil || ack.Type != handshakeTypeAck || ack.InstanceID != instanceID {
		return errHandshakeAckLost
	}
	return nil
}

func validReadyHandshake(ready handshakeMessage, instanceID string, expectedPID int) bool {
	return ready.Type == handshakeTypeReady &&
		ready.InstanceID == instanceID &&
		ready.PID > 0 &&
		(expectedPID <= 0 || ready.PID == expectedPID) &&
		ready.StartTicks > 0
}

func runChildHandshake(
	ctx context.Context,
	conn net.Conn,
	instanceID string,
	pid int,
	startTicks int64,
) error {
	_, err := runChildHandshakeWithCommit(ctx, conn, instanceID, pid, startTicks)
	return err
}

func runChildHandshakeWithCommit(
	ctx context.Context,
	conn net.Conn,
	instanceID string,
	pid int,
	startTicks int64,
) (detachedCommitMsg, error) {
	if conn == nil || !validInstanceID(instanceID) || pid <= 0 || startTicks <= 0 {
		return detachedCommitMsg{}, errHandshakeAborted
	}
	deadline := handshakeDeadline(ctx, detachedHandshakeTimeout)
	_ = conn.SetDeadline(deadline)

	ready := handshakeMessage{
		Type:       handshakeTypeReady,
		InstanceID: instanceID,
		PID:        pid,
		StartTicks: startTicks,
	}
	if err := writeJSONLine(conn, ready); err != nil {
		return detachedCommitMsg{}, errHandshakeAborted
	}
	var commit handshakeMessage
	if err := readJSONLine(conn, maxHandshakeMsgBytes, &commit); err != nil {
		return detachedCommitMsg{}, errHandshakeAborted
	}
	if commit.Type != handshakeTypeCommit || commit.InstanceID != instanceID {
		return detachedCommitMsg{}, errHandshakeAborted
	}
	result := detachedCommitMsg{
		TransactionID:  commit.TransactionID,
		ActivationKind: commit.ActivationKind,
	}
	if !validDetachedCommit(result) {
		return detachedCommitMsg{}, errHandshakeAborted
	}
	if err := writeJSONLine(conn, handshakeMessage{Type: handshakeTypeAck, InstanceID: instanceID}); err != nil {
		return detachedCommitMsg{}, errHandshakeAborted
	}
	return result, nil
}

func handshakeDeadline(ctx context.Context, maxWait time.Duration) time.Time {
	deadline := time.Now().Add(maxWait)
	if ctx != nil {
		if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
			return d
		}
	}
	return deadline
}

func writeJSONLine(w io.Writer, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	_, err = w.Write(data)
	return err
}

func readJSONLine(r io.Reader, limit int64, dst any) error {
	br := bufio.NewReader(io.LimitReader(r, limit))
	line, err := br.ReadBytes('\n')
	if err != nil && (!errors.Is(err, io.EOF) || len(line) == 0) {
		return err
	}
	if len(line) == 0 || int64(len(line)) >= limit && line[len(line)-1] != '\n' {
		return errors.New("message too large or empty")
	}
	return json.Unmarshal(line, dst, json.RejectUnknownMembers(true))
}
