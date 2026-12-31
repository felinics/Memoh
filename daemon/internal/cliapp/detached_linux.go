//go:build linux

package cliapp

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/clientcmd"
	"github.com/felinics/memoh/v2/daemon/internal/clientversion"
	"github.com/felinics/memoh/v2/daemon/internal/proc"
	"github.com/felinics/memoh/v2/daemon/internal/statelock"
	"github.com/felinics/memoh/v2/daemon/internal/upstream"
)

const (
	detachedHandshakeFD = 3
	linuxBootIDPath     = "/proc/sys/kernel/random/boot_id"
)

func linuxBootID() (string, error) {
	data, err := os.ReadFile(linuxBootIDPath)
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(data))
	if id == "" || !safeRuntimeText(id, 128) || strings.ContainsAny(id, " \t") {
		return "", errors.New("invalid boot id")
	}
	return id, nil
}

func linuxInspectLiveProcess(pid int) (liveProcessInfo, error) {
	id, err := proc.Lookup(pid)
	if errors.Is(err, proc.ErrNotFound) {
		return liveProcessInfo{alive: false, pid: pid}, nil
	}
	if err != nil {
		return liveProcessInfo{}, err
	}
	procDir := filepath.Join("/proc", strconv.Itoa(pid))
	dirInfo, err := os.Stat(procDir)
	if errors.Is(err, os.ErrNotExist) {
		return liveProcessInfo{alive: false, pid: pid}, nil
	}
	if err != nil {
		return liveProcessInfo{}, err
	}
	st, ok := dirInfo.Sys().(*syscall.Stat_t)
	if !ok {
		return liveProcessInfo{}, errors.New("cannot read process uid")
	}
	exeInfo, err := os.Stat(filepath.Join(procDir, "exe"))
	if errors.Is(err, os.ErrNotExist) {
		return liveProcessInfo{alive: false, pid: pid}, nil
	}
	if err != nil {
		return liveProcessInfo{}, err
	}
	exeDev, exeIno, ok := fileDevIno(exeInfo)
	if !ok {
		return liveProcessInfo{}, errors.New("cannot read process executable identity")
	}
	return liveProcessInfo{
		alive:      true,
		uid:        int(st.Uid),
		pid:        pid,
		startTicks: id.StartTime,
		exeDev:     exeDev,
		exeIno:     exeIno,
	}, nil
}

func linuxControlSocketAddr(instanceID string) string {
	return "\x00memohd-ctrl-" + instanceID
}

func linuxListenControl(ctx context.Context, instanceID string) (net.Listener, error) {
	if !validInstanceID(instanceID) {
		return nil, errors.New("invalid instance id")
	}
	var lc net.ListenConfig
	return lc.Listen(ctx, "unix", linuxControlSocketAddr(instanceID))
}

func linuxDialControl(ctx context.Context, instanceID string) (net.Conn, error) {
	if !validInstanceID(instanceID) {
		return nil, errors.New("invalid instance id")
	}
	var d net.Dialer
	d.Timeout = controlSocketTimeout
	return d.DialContext(ctx, "unix", linuxControlSocketAddr(instanceID))
}

func linuxPeerCred(conn net.Conn) (peerCredentials, error) {
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return peerCredentials{}, errors.New("control connection is not a unix socket")
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return peerCredentials{}, err
	}
	var ucred *unix.Ucred
	var credErr error
	if ctrlErr := raw.Control(func(fd uintptr) {
		ucred, credErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); ctrlErr != nil {
		return peerCredentials{}, ctrlErr
	}
	if credErr != nil || ucred == nil {
		return peerCredentials{}, errors.New("cannot verify unix peer credentials")
	}
	return peerCredentials{uid: int(ucred.Uid), pid: int(ucred.Pid)}, nil
}

func spawnDetachedChild(ctx context.Context, i *installation, r registration, instanceID, wsDir string) error {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return clikit.Configf("cannot create detached handshake socket")
	}
	parentFile := os.NewFile(uintptr(fds[0]), "detached-parent")
	childFile := os.NewFile(uintptr(fds[1]), "detached-child")
	parentConn, connErr := net.FileConn(parentFile)
	_ = parentFile.Close()
	if connErr != nil {
		_ = childFile.Close()
		return clikit.Configf("cannot initialize detached handshake socket")
	}
	defer func() { _ = parentConn.Close() }()

	cmd := exec.CommandContext(context.WithoutCancel(ctx), i.launcher, detachedRunCommand, "--instance-id", instanceID) //nolint:gosec // G204: launches the verified installed native executable directly without a shell.
	cmd.Env = detachedChildEnv(os.LookupEnv)
	cmd.Dir = r.Workdir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.ExtraFiles = []*os.File{childFile}
	startErr := cmd.Start()
	_ = childFile.Close()
	if startErr != nil {
		return clikit.Configf("cannot start detached daemon process")
	}
	childPID := cmd.Process.Pid
	defer func() { _ = cmd.Process.Release() }()

	hostReady := hostingRecord{
		Schema:     runtimeRecordSchema,
		Mode:       hostingModeDetached,
		Workspace:  r.Workspace,
		Connector:  r.Connector,
		Workdir:    r.Workdir,
		Launcher:   i.launcher,
		Phase:      hostingPhaseReady,
		InstanceID: instanceID,
	}
	verifyReady := func(ready handshakeMessage) error {
		return i.verifyDetachedChildReady(ctx, hostReady, ready, wsDir)
	}
	beforeCommit := func() error {
		return writeHostingRecord(i.root, hostReady)
	}
	return runParentHandshake(ctx, parentConn, instanceID, childPID, verifyReady, beforeCommit)
}

func (i *installation) verifyDetachedChildReady(ctx context.Context, host hostingRecord, ready handshakeMessage, wsDir string) error {
	procRec, exists, err := readProcessRecord(i.root)
	if err != nil || !exists {
		return clikit.Configf("detached daemon did not publish a valid process record")
	}
	if procRec.InstanceID != host.InstanceID || procRec.PID != ready.PID || procRec.StartTicks != ready.StartTicks {
		return errIdentityMismatch
	}
	launcherInfo, statErr := os.Stat(i.launcher)
	if statErr != nil {
		return clikit.Configf("cannot inspect launcher executable")
	}
	launcherDev, launcherIno, ok := fileDevIno(launcherInfo)
	if !ok || procRec.ExeDev != launcherDev || procRec.ExeIno != launcherIno {
		return errIdentityMismatch
	}
	state, inspectErr := i.hosting.verifyProcessIdentity(ctx, host, procRec, wsDir)
	if inspectErr != nil || state != instanceStateRunning {
		if inspectErr != nil {
			return inspectErr
		}
		return errIdentityMismatch
	}
	return nil
}

func runDetachedChild(args []string, stderr io.Writer) int {
	instanceID, err := parseDetachedChildArgs(args)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "memoh: internal detached runner requires a valid launcher handshake")
		return clikit.ExitUsage
	}
	if !clientcmd.CleanEnvironment() || !clientcmd.PersonalAccount() {
		_, _ = fmt.Fprintln(stderr, "memoh: detached daemon requires a clean unelevated user account")
		return clikit.ExitConfig
	}
	native := installedExecutable()
	if native == "" {
		return refuseInstallation(stderr)
	}
	handshakeConn, err := inheritDetachedHandshakeConn()
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "memoh: internal detached runner requires a valid launcher handshake")
		return clikit.ExitConfig
	}
	defer func() { _ = handshakeConn.Close() }()
	return executeDetachedChild(native, instanceID, handshakeConn, stderr)
}

func parseDetachedChildArgs(args []string) (string, error) {
	if containsSecretArg(args) {
		return "", errors.New("secret argument refused")
	}
	fs := flag.NewFlagSet(detachedRunCommand, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	instanceID := fs.String("instance-id", "", "")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || !validInstanceID(*instanceID) {
		return "", errors.New("invalid detached runner arguments")
	}
	return *instanceID, nil
}

func inheritDetachedHandshakeConn() (net.Conn, error) {
	sockType, err := unix.GetsockoptInt(detachedHandshakeFD, unix.SOL_SOCKET, unix.SO_TYPE)
	if err != nil || sockType != unix.SOCK_STREAM {
		return nil, errors.New("missing stream socket handshake fd")
	}
	sa, err := unix.Getsockname(detachedHandshakeFD)
	if err != nil {
		return nil, errors.New("missing unix socket handshake fd")
	}
	if _, ok := sa.(*unix.SockaddrUnix); !ok {
		return nil, errors.New("handshake fd is not a unix domain socket")
	}
	ucred, err := unix.GetsockoptUcred(detachedHandshakeFD, unix.SOL_SOCKET, unix.SO_PEERCRED)
	if err != nil || ucred == nil || int(ucred.Uid) != os.Geteuid() || ucred.Pid <= 0 {
		return nil, errors.New("handshake socket peer credentials invalid")
	}
	unix.CloseOnExec(detachedHandshakeFD)
	f := os.NewFile(detachedHandshakeFD, "detached-handshake")
	if f == nil {
		return nil, errors.New("cannot wrap handshake fd")
	}
	conn, connErr := net.FileConn(f)
	_ = f.Close()
	if connErr != nil {
		return nil, connErr
	}
	return conn, nil
}

func executeDetachedChild(native, instanceID string, handshakeConn net.Conn, stderr io.Writer) int {
	ctx, stop := foregroundSignalContext()
	defer stop()
	cfg, serviceDir, err := loadDetachedChildConfig(ctx, native, instanceID)
	if err != nil {
		_ = writeJSONLine(handshakeConn, handshakeMessage{Type: handshakeTypeAbort, InstanceID: instanceID, Error: "config_invalid"})
		return daemonFailure(stderr, err)
	}
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	var ctrl *controlServer
	defer func() { ctrl.close() }()

	hooks := serveHooks{
		onLocalReadyErr: func(readyCtx context.Context, lock *statelock.Lock) error {
			srv, procRec, readyErr := publishHostedProcess(readyCtx, serviceDir, instanceID, hostingModeDetached, cfg.stateDir, lock, cancelRun)
			if readyErr != nil {
				_ = writeJSONLine(handshakeConn, handshakeMessage{Type: handshakeTypeAbort, InstanceID: instanceID, Error: "local_ready_failed"})
				return readyErr
			}
			ctrl = srv
			if hsErr := runChildHandshake(readyCtx, handshakeConn, instanceID, procRec.PID, procRec.StartTicks); hsErr != nil {
				srv.close()
				ctrl = nil
				cleanupProcessRecord(serviceDir, instanceID)
				return hsErr
			}
			_ = handshakeConn.Close()
			return nil
		},
		onManualRequired: func(minimum uint64, lockStillHeld func() bool) {
			recordManualUpdateRequiredIfOwned(serviceDir, instanceID, hostingModeDetached, minimum, lockStillHeld)
			recordProcessExitReason(serviceDir, instanceID, exitReasonManualUpdateRequired)
		},
		onExit: func(runErr error) {
			recordProcessExitReason(serviceDir, instanceID, classifyExitReason(runErr, ctx.Err() != nil))
		},
	}
	err = serveWithHooks(runCtx, native, cfg, slog.New(slog.DiscardHandler), nil, os.LookupEnv, hooks)
	return finishHostedDaemonRun(err, ctx.Err() != nil, stderr)
}

func loadDetachedChildConfig(ctx context.Context, native, instanceID string) (config, string, error) {
	serviceDir, err := defaultServiceDir()
	if err != nil {
		return config{}, "", err
	}
	root, err := openVerifiedServiceRootReadOnly(serviceDir)
	if err != nil {
		return config{}, "", err
	}
	defer func() { _ = root.Close() }()
	r, err := loadVerifiedSavedRegistration(native)
	if err != nil {
		return config{}, "", err
	}
	host, hasHost, hostErr := readHostingRecord(root)
	if hostErr != nil || !hasHost || host.Mode != hostingModeDetached || host.Phase != hostingPhaseStarting ||
		host.InstanceID != instanceID || host.Workspace != r.Workspace || host.Connector != r.Connector ||
		host.Workdir != r.Workdir || host.Launcher != native {
		return config{}, "", clikit.Configf("detached hosting record does not match startup parameters")
	}
	cfg, err := buildRegisteredConfig(ctx, native, r)
	if err != nil {
		return config{}, "", err
	}
	return cfg, serviceDir, nil
}

func runLinuxForeground(
	ctx context.Context,
	local *installation,
	r registration,
	cfg config,
	instanceID string,
	stderr io.Writer,
	lookupEnv func(string) (string, bool),
) error {
	serviceDir := local.root.Name()
	hostReady := hostingRecord{
		Schema:     runtimeRecordSchema,
		Mode:       hostingModeForeground,
		Workspace:  r.Workspace,
		Connector:  r.Connector,
		Workdir:    r.Workdir,
		Launcher:   local.launcher,
		Phase:      hostingPhaseReady,
		InstanceID: instanceID,
	}
	var ctrl *controlServer
	defer func() { ctrl.close() }()
	releasedG := false
	hooks := serveHooks{
		onLocalReadyErr: func(readyCtx context.Context, lock *statelock.Lock) error {
			srv, _, readyErr := publishHostedProcess(readyCtx, serviceDir, instanceID, hostingModeForeground, cfg.stateDir, lock, nil)
			if readyErr != nil {
				return readyErr
			}
			if writeErr := writeHostingRecord(local.root, hostReady); writeErr != nil {
				srv.close()
				cleanupProcessRecord(serviceDir, instanceID)
				return writeErr
			}
			ctrl = srv
			local.close()
			releasedG = true
			return nil
		},
		onManualRequired: func(minimum uint64, lockStillHeld func() bool) {
			recordManualUpdateRequiredIfOwned(serviceDir, instanceID, hostingModeForeground, minimum, lockStillHeld)
			recordProcessExitReason(serviceDir, instanceID, exitReasonManualUpdateRequired)
		},
		onExit: func(runErr error) {
			recordProcessExitReason(serviceDir, instanceID, classifyExitReason(runErr, ctx.Err() != nil))
		},
	}
	err := serveWithHooks(ctx, local.launcher, cfg, slog.New(slog.NewTextHandler(stderr, nil)), nil, lookupEnv, hooks)
	return finishLinuxForeground(ctx, local, serviceDir, instanceID, hostReady, releasedG, err)
}

func finishLinuxForeground(
	ctx context.Context,
	local *installation,
	serviceDir string,
	instanceID string,
	hostReady hostingRecord,
	releasedG bool,
	err error,
) error {
	if !releasedG {
		hostReady.Phase = hostingPhaseStopped
		_ = writeHostingRecord(local.root, hostReady)
		_ = removeProcessRecordIfMatch(local.root, instanceID)
	} else {
		markForegroundStoppedBestEffort(local.launcher, serviceDir, instanceID)
	}
	if _, required := errors.AsType[*clientversion.RequiredError](err); required && ctx.Err() == nil {
		return &clikit.ExitError{
			Code: clikit.ExitUnavailable,
			Err:  errors.New("server requires a newer client; download and run the official installer for your platform"),
		}
	}
	return err
}

func publishHostedProcess(
	ctx context.Context,
	serviceDir string,
	instanceID string,
	mode hostingMode,
	stateDir string,
	lock *statelock.Lock,
	cancelRun context.CancelFunc,
) (*controlServer, processRecord, error) {
	procRec, lockPath, err := buildHostedProcessRecord(instanceID, mode, stateDir, lock)
	if err != nil {
		return nil, processRecord{}, err
	}
	ln, err := linuxListenControl(ctx, instanceID)
	if err != nil {
		return nil, processRecord{}, err
	}
	srv := startControlServer(controlServerConfig{
		listener:   ln,
		instanceID: instanceID,
		mode:       mode,
		pid:        procRec.PID,
		uid:        procRec.UID,
		stateDir:   stateDir,
		lockHeld: func() bool {
			info, statErr := os.Lstat(lockPath)
			return statErr == nil && lock.Matches(info)
		},
		peerCred: linuxPeerCred,
		onStop:   cancelRun,
	})
	root, err := openVerifiedServiceRootReadOnly(serviceDir)
	if err != nil {
		srv.close()
		return nil, processRecord{}, err
	}
	defer func() { _ = root.Close() }()
	if writeErr := writeProcessRecord(root, procRec); writeErr != nil {
		srv.close()
		return nil, processRecord{}, writeErr
	}
	return srv, procRec, nil
}

func buildHostedProcessRecord(instanceID string, mode hostingMode, stateDir string, lock *statelock.Lock) (processRecord, string, error) {
	selfInfo, err := linuxInspectLiveProcess(os.Getpid())
	if err != nil || !selfInfo.alive {
		return processRecord{}, "", errors.New("cannot inspect current process identity")
	}
	bootID, err := linuxBootID()
	if err != nil {
		return processRecord{}, "", err
	}
	lockPath := filepath.Join(stateDir, statelock.FileName)
	lockInfo, err := os.Lstat(lockPath)
	if err != nil || !lock.Matches(lockInfo) {
		return processRecord{}, "", errors.New("workspace lock verification failed")
	}
	lockDev, lockIno, ok := fileDevIno(lockInfo)
	if !ok {
		return processRecord{}, "", errors.New("cannot read workspace lock identity")
	}
	procRec := processRecord{
		Schema:     runtimeRecordSchema,
		InstanceID: instanceID,
		Mode:       mode,
		UID:        selfInfo.uid,
		PID:        selfInfo.pid,
		BootID:     bootID,
		StartTicks: selfInfo.startTicks,
		ExeDev:     selfInfo.exeDev,
		ExeIno:     selfInfo.exeIno,
		StateDir:   stateDir,
		LockDev:    lockDev,
		LockIno:    lockIno,
	}
	return procRec, lockPath, nil
}

func cleanupProcessRecord(serviceDir, instanceID string) {
	root, err := openVerifiedServiceRootReadOnly(serviceDir)
	if err != nil {
		return
	}
	defer func() { _ = root.Close() }()
	_ = removeProcessRecordIfMatch(root, instanceID)
}

func recordProcessExitReason(serviceDir, instanceID, reason string) {
	if reason == "" {
		return
	}
	root, err := openVerifiedServiceRootReadOnly(serviceDir)
	if err != nil {
		return
	}
	defer func() { _ = root.Close() }()
	rec, exists, err := readProcessRecord(root)
	if err != nil || !exists || rec.InstanceID != instanceID {
		return
	}
	rec.ExitReason = reason
	_ = writeProcessRecord(root, rec)
}

func markForegroundStoppedBestEffort(launcher, serviceDir, instanceID string) {
	local, err := openInstallation(launcher, serviceDir)
	if err != nil {
		return
	}
	defer local.close()
	host, exists, err := readHostingRecord(local.root)
	if err != nil || !exists || host.Mode != hostingModeForeground || host.InstanceID != instanceID {
		return
	}
	host.Phase = hostingPhaseStopped
	_ = writeHostingRecord(local.root, host)
}

func classifyExitReason(runErr error, canceled bool) string {
	if runErr == nil || canceled {
		return exitReasonStopped
	}
	if _, required := errors.AsType[*clientversion.RequiredError](runErr); required {
		return exitReasonManualUpdateRequired
	}
	if errors.Is(runErr, upstream.ErrRevoked) {
		return exitReasonRevoked
	}
	return exitReasonError
}

func finishHostedDaemonRun(err error, canceled bool, stderr io.Writer) int {
	if err == nil || canceled {
		return clikit.ExitOK
	}
	if _, required := errors.AsType[*clientversion.RequiredError](err); required {
		_, _ = fmt.Fprintln(stderr, "memoh: server requires a newer client; download and run the official installer for your platform")
		return clikit.ExitUnavailable
	}
	return daemonFailure(stderr, err)
}
