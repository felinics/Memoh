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
	"time"

	"golang.org/x/sys/unix"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/clientcmd"
	"github.com/felinics/memoh/v2/daemon/internal/clientversion"
	"github.com/felinics/memoh/v2/daemon/internal/daemon"
	"github.com/felinics/memoh/v2/daemon/internal/proc"
	"github.com/felinics/memoh/v2/daemon/internal/selfupdate"
	"github.com/felinics/memoh/v2/daemon/internal/statelock"
	"github.com/felinics/memoh/v2/daemon/internal/upstream"
)

const (
	detachedHandshakeFD = 3
	linuxBootIDPath     = "/proc/sys/kernel/random/boot_id"
)

type detachedChildRunner struct {
	native        string
	serviceDir    string
	instanceID    string
	cfg           config
	lock          *statelock.Lock
	ownerHost     *ownerRuntimeHost
	updater       *daemonUpdater
	runningPolicy updatePolicy
	handshakeConn net.Conn
	stderr        io.Writer
	cancelRun     context.CancelFunc
	setCtrl       func(*controlServer)
	closeCtrl     func()
	releaseLock   func()
	startupDone   bool
}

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
	return spawnDetachedChildWithCommit(ctx, i, r, instanceID, wsDir, detachedCommitMsg{})
}

func spawnDetachedChildWithCommit(
	ctx context.Context,
	i *installation,
	r registration,
	instanceID string,
	wsDir string,
	commit detachedCommitMsg,
) error {
	if !validDetachedCommit(commit) {
		return errHandshakeAborted
	}
	parentConn, childFile, err := newDetachedHandshakeSocketpair()
	if err != nil {
		return err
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
	go func() { _ = cmd.Wait() }()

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
	return runParentHandshakeWithCommit(ctx, parentConn, instanceID, childPID, commit, verifyReady, beforeCommit)
}

func newDetachedHandshakeSocketpair() (net.Conn, *os.File, error) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, nil, clikit.Configf("cannot create detached handshake socket")
	}
	parentFile := os.NewFile(uintptr(fds[0]), "detached-parent")
	childFile := os.NewFile(uintptr(fds[1]), "detached-child")
	parentConn, connErr := net.FileConn(parentFile)
	_ = parentFile.Close()
	if connErr != nil {
		_ = childFile.Close()
		return nil, nil, clikit.Configf("cannot initialize detached handshake socket")
	}
	return parentConn, childFile, nil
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
	if mkErr := os.MkdirAll(cfg.stateDir, 0o700); mkErr != nil {
		_ = writeJSONLine(handshakeConn, handshakeMessage{Type: handshakeTypeAbort, InstanceID: instanceID, Error: "state_dir_failed"})
		return daemonFailure(stderr, fmt.Errorf("create state directory: %w", mkErr))
	}
	lock, err := statelock.Acquire(cfg.stateDir)
	if err != nil {
		_ = writeJSONLine(handshakeConn, handshakeMessage{Type: handshakeTypeAbort, InstanceID: instanceID, Error: "lock_failed"})
		return daemonFailure(stderr, err)
	}
	released := false
	releaseLock := func() {
		if !released {
			released = true
			_ = lock.Release()
		}
	}
	defer releaseLock()

	updater, runningPolicy := openDetachedUpdater(native, serviceDir, instanceID, os.LookupEnv)
	defer updater.close()

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	var ctrl *controlServer
	closeCtrl := func() {
		ctrl.close()
		ctrl = nil
	}
	defer closeCtrl()

	runner := &detachedChildRunner{
		native:        native,
		serviceDir:    serviceDir,
		instanceID:    instanceID,
		cfg:           cfg,
		lock:          lock,
		updater:       updater,
		runningPolicy: runningPolicy,
		handshakeConn: handshakeConn,
		stderr:        stderr,
		cancelRun:     cancelRun,
		setCtrl:       func(srv *controlServer) { ctrl = srv },
		closeCtrl:     closeCtrl,
		releaseLock:   releaseLock,
	}
	return runner.run(ctx, runCtx)
}

func (r *detachedChildRunner) run(outerCtx, runCtx context.Context) int {
	logger := slog.New(slog.DiscardHandler)
	for {
		hooks := r.iterationHooks(runCtx)
		err := serveWithHeldLock(runCtx, r.native, r.cfg, r.lock, logger, r.updater, os.LookupEnv, hooks)
		code, cont := r.handleServeResult(outerCtx, runCtx, err)
		if !cont {
			return code
		}
	}
}

func (r *detachedChildRunner) iterationHooks(runCtx context.Context) serveHooks {
	hooks := serveHooks{
		skipStartupReceipt: true,
		ownerInstanceID:    r.instanceID,
		deferOwnerIPC:      !r.startupDone,
		onOwnerHost: func(host *ownerRuntimeHost) {
			r.ownerHost = host
		},
	}
	if r.startupDone {
		return hooks
	}
	hooks.onLocalReadyErr = func(readyCtx context.Context, heldLock *statelock.Lock) error {
		return r.completeStartupHandshake(readyCtx, runCtx, heldLock)
	}
	return hooks
}

func (r *detachedChildRunner) completeStartupHandshake(readyCtx, runCtx context.Context, heldLock *statelock.Lock) error {
	srv, procRec, readyErr := publishHostedProcess(
		readyCtx, r.serviceDir, r.instanceID, hostingModeDetached, r.cfg.stateDir, heldLock, r.runningPolicy, r.cancelRun,
	)
	if readyErr != nil {
		_ = writeJSONLine(r.handshakeConn, handshakeMessage{Type: handshakeTypeAbort, InstanceID: r.instanceID, Error: "local_ready_failed"})
		return readyErr
	}
	r.setCtrl(srv)
	peer, peerErr := linuxPeerCred(r.handshakeConn)
	commit, hsErr := runChildHandshakeWithCommit(readyCtx, r.handshakeConn, r.instanceID, procRec.PID, procRec.StartTicks)
	if hsErr != nil {
		r.closeCtrl()
		cleanupProcessRecord(r.serviceDir, r.instanceID)
		return hsErr
	}
	_ = r.handshakeConn.Close()
	if settleErr := r.handleCommitActivation(readyCtx, procRec, peer, peerErr, commit); settleErr != nil {
		return settleErr
	}
	if r.ownerHost != nil {
		if pubErr := publishOwnerIPC(r.ownerHost, nil); pubErr != nil { //nolint:contextcheck // owneripc.StartServer binds the local Unix socket/pipe synchronously without a context parameter.
			return pubErr
		}
	}
	r.startupDone = true
	if r.updater != nil {
		r.updater.reloadState()
		r.updater.startPeriodic(runCtx)
	}
	return nil
}

func (r *detachedChildRunner) handleCommitActivation(
	ctx context.Context,
	procRec processRecord,
	peer peerCredentials,
	peerErr error,
	commit detachedCommitMsg,
) error {
	switch commit.ActivationKind {
	case "":
		return nil
	case activationKindUpdateTarget:
		return confirmAndSettleDetachedUpdateTarget(
			ctx, r.serviceDir, r.native, r.instanceID, procRec, r.runningPolicy, peer, peerErr, commit.TransactionID, r.lockStillHeld,
		)
	case activationKindUpdateRollback:
		return waitDetachedUpdateSettled(ctx, r.serviceDir, commit.TransactionID, true)
	default:
		return errHandshakeAborted
	}
}

func (r *detachedChildRunner) handleServeResult(outerCtx, runCtx context.Context, err error) (int, bool) {
	r.updater.stopPeriodic()
	if err == nil || runCtx.Err() != nil {
		recordProcessExitReason(r.serviceDir, r.instanceID, exitReasonStopped)
		r.finishShutdown()
		return clikit.ExitOK, false
	}
	if required, ok := errors.AsType[*clientversion.RequiredError](err); ok && required != nil {
		return r.handleMandatoryRequired(runCtx, required), false
	}
	if errors.Is(err, daemon.ErrLocalUpdateDrain) && r.updater != nil && r.updater.enabled {
		return r.handlePeriodicDrain(runCtx)
	}
	recordProcessExitReason(r.serviceDir, r.instanceID, classifyExitReason(err, outerCtx.Err() != nil))
	r.finishShutdown()
	return finishHostedDaemonRun(err, outerCtx.Err() != nil, r.stderr), false
}

func (r *detachedChildRunner) handleMandatoryRequired(runCtx context.Context, required *clientversion.RequiredError) int {
	if r.updater == nil || !r.updater.enabled {
		recordManualUpdateRequiredIfOwned(r.serviceDir, r.instanceID, hostingModeDetached, required.Minimum, r.lockStillHeld)
		recordProcessExitReason(r.serviceDir, r.instanceID, exitReasonManualUpdateRequired)
		r.finishShutdown()
		return finishHostedDaemonRun(required, false, r.stderr)
	}
	r.updater.resetDrain()
	handedOff, code := r.updater.handleDetachedMandatory(runCtx, required.Minimum, r.stderr)
	if handedOff {
		r.finishShutdown()
		return clikit.ExitOK
	}
	if runCtx.Err() != nil {
		recordProcessExitReason(r.serviceDir, r.instanceID, exitReasonStopped)
	} else {
		recordProcessExitReason(r.serviceDir, r.instanceID, exitReasonError)
	}
	r.finishShutdown()
	return code
}

func (r *detachedChildRunner) handlePeriodicDrain(runCtx context.Context) (int, bool) {
	if plan, ok := r.updater.takePlan(); ok {
		handoffErr := r.updater.handoff(runCtx, plan)
		if handoffErr == nil {
			r.finishShutdown()
			return clikit.ExitOK, false
		}
		if errors.Is(handoffErr, errHandoffUncertain) {
			recordProcessExitReason(r.serviceDir, r.instanceID, exitReasonError)
			r.finishShutdown()
			return clikit.ExitUnavailable, false
		}
	}
	r.updater.resetDrain()
	r.updater.startPeriodic(runCtx)
	return 0, true
}

func (r *detachedChildRunner) lockStillHeld() bool {
	info, err := os.Lstat(filepath.Join(r.cfg.stateDir, statelock.FileName))
	return err == nil && r.lock.Matches(info)
}

func (r *detachedChildRunner) finishShutdown() {
	r.closeCtrl()
	r.releaseLock()
}

func openDetachedUpdater(native, serviceDir, instanceID string, lookupEnv func(string) (string, bool)) (*daemonUpdater, updatePolicy) {
	if native == "" || clientversion.ValidateBuildVersion(clientversion.Build) != nil {
		return nil, updatePolicyDisabled
	}
	if lookupEnv != nil {
		if val, ok := lookupEnv(selfupdate.NoAutoUpdateEnv); ok && val == "1" {
			return nil, updatePolicyDisabled
		}
	}
	root, err := openVerifiedServiceRootReadOnly(serviceDir)
	if err != nil {
		return nil, updatePolicyDisabled
	}
	inst, ok, err := selfupdate.Load(root)
	if err != nil || !ok || inst.Validate(native) != nil ||
		!strings.HasPrefix(inst.BaseURL, "https://") || !selfupdate.AutoUpdateEnabled(inst, lookupEnv) {
		_ = root.Close()
		return nil, updatePolicyDisabled
	}
	driver := newDetachedUpdateDriverForDaemon(lookupEnv)
	return newDaemonUpdaterWithDriver(serviceDir, root, native, inst, driver, "", instanceID, lookupEnv), updatePolicyAuto
}

func confirmAndSettleDetachedUpdateTarget(
	ctx context.Context,
	serviceDir string,
	native string,
	instanceID string,
	procRec processRecord,
	runningPolicy updatePolicy,
	peer peerCredentials,
	peerErr error,
	txID string,
	lockStillHeld func() bool,
) error {
	if runningPolicy != updatePolicyAuto || peerErr != nil || peer.uid != os.Geteuid() || peer.pid <= 0 {
		return clikit.Configf("detached update target activation is not authorized")
	}
	if lockStillHeld == nil || !lockStillHeld() {
		return clikit.Configf("workspace lock was lost before health receipt")
	}
	version := clientversion.SemVer()
	if err := verifyDetachedTargetTx(serviceDir, txID, version, native); err != nil {
		return err
	}
	if err := verifyDetachedTargetRuntime(serviceDir, native, instanceID, procRec); err != nil {
		return err
	}
	if err := selfupdate.WriteHealthReceipt(serviceDir, txID, version); err != nil {
		return err
	}
	return waitDetachedUpdateSettled(ctx, serviceDir, txID, false)
}

func verifyDetachedTargetTx(serviceDir, txID, version, native string) error {
	tx, err := selfupdate.LoadTransaction(selfupdate.TxDir(serviceDir, txID))
	if err != nil || tx.ID != txID || tx.Phase != selfupdate.PhaseRestarting || tx.TargetVersion != version {
		return clikit.Configf("update transaction does not match detached target startup")
	}
	if !validInstanceID(tx.DetachedInstanceID) || tx.ServiceDefPath != "" || tx.ServiceBackup != "" || tx.Installation.Native != native {
		return clikit.Configf("update transaction metadata is invalid for detached target startup")
	}
	return nil
}

func verifyDetachedTargetRuntime(serviceDir, native, instanceID string, procRec processRecord) error {
	root, err := openVerifiedServiceRootReadOnly(serviceDir)
	if err != nil {
		return err
	}
	host, hasHost, hostErr := readHostingRecord(root)
	diskProc, hasProc, procErr := readProcessRecord(root)
	_ = root.Close()
	if hostErr != nil || !hasHost || host.Mode != hostingModeDetached || host.Phase != hostingPhaseReady ||
		host.InstanceID != instanceID || host.Launcher != native {
		return errIdentityMismatch
	}
	if procErr != nil || !hasProc || diskProc != procRec {
		return errIdentityMismatch
	}
	return nil
}

func waitDetachedUpdateSettled(ctx context.Context, serviceDir, txID string, restoring bool) error {
	txDir := selfupdate.TxDir(serviceDir, txID)
	waitCtx, cancel := context.WithTimeout(ctx, detachedSettleTimeout)
	defer cancel()
	ticker := time.NewTicker(detachedSettlePollInterval)
	defer ticker.Stop()
	for {
		switch checkDetachedUpdateSettled(txDir, restoring) {
		case 1:
			return nil
		case -1:
			return errors.New(selfupdate.ErrCodeRestartFailed)
		}
		select {
		case <-waitCtx.Done():
			return waitCtx.Err()
		case <-ticker.C:
		}
	}
}

func checkDetachedUpdateSettled(txDir string, restoring bool) int {
	tx, err := selfupdate.LoadTransaction(txDir)
	if err != nil {
		return 0
	}
	if restoring {
		if tx.Phase == selfupdate.PhaseRolledBack || tx.Phase == selfupdate.PhaseRollbackRequired {
			return 1
		}
		return 0
	}
	if tx.Phase == selfupdate.PhaseHealthy {
		return 1
	}
	if tx.Phase == selfupdate.PhaseRolledBack || tx.Phase == selfupdate.PhaseRollbackRequired {
		return -1
	}
	return 0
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
			srv, _, readyErr := publishHostedProcess(readyCtx, serviceDir, instanceID, hostingModeForeground, cfg.stateDir, lock, updatePolicyManual, nil)
			if readyErr != nil {
				return readyErr
			}
			if writeErr := writeHostingRecord(local.root, hostReady); writeErr != nil {
				srv.close()
				cleanupProcessRecord(serviceDir, instanceID)
				return writeErr
			}
			if finErr := finalizeForegroundLocalReady(local); finErr != nil {
				srv.close()
				cleanupProcessRecord(serviceDir, instanceID)
				return finErr
			}
			ctrl = srv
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
	policy updatePolicy,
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
		listener:     ln,
		instanceID:   instanceID,
		mode:         mode,
		pid:          procRec.PID,
		uid:          procRec.UID,
		stateDir:     stateDir,
		updatePolicy: policy,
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
