// Package cliapp implements configuration loading, TLS transport wiring,
// subcommand dispatch, and process lifecycle management for memohd.
package cliapp

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	connectrpc "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/clientcmd"
	"github.com/felinics/memoh/v2/daemon/internal/clientversion"
	"github.com/felinics/memoh/v2/daemon/internal/daemon"
	"github.com/felinics/memoh/v2/daemon/internal/ownerauth"
	"github.com/felinics/memoh/v2/daemon/internal/selfupdate"
	"github.com/felinics/memoh/v2/daemon/internal/service"
	"github.com/felinics/memoh/v2/daemon/internal/statelock"
	"github.com/felinics/memoh/v2/daemon/internal/store"
	"github.com/felinics/memoh/v2/daemon/internal/trustedpath"
	"github.com/felinics/memoh/v2/daemon/internal/upstream"
	upstreamconnect "github.com/felinics/memoh/v2/daemon/internal/upstream/connect"
	"github.com/felinics/memoh/v2/daemon/owneripc"
)

// requestTimeout bounds one exchange with the server; for the link, it
// bounds only the WebSocket handshake.
const (
	requestTimeout      = 30 * time.Second
	linkBindGraceWindow = 5 * time.Second
)

// credentialTransport authenticates every request to the server.
type credentialTransport struct {
	next  http.RoundTripper
	token string
}

type serveHooks struct {
	onLocalReadyErr    func(context.Context, *statelock.Lock) error
	onFirstOnline      func()
	onManualRequired   func(uint64, func() bool)
	onExit             func(error)
	skipStartupReceipt bool
	ownerRemote        ownerauth.RemoteClient
	ownerInstanceID    string
	deferOwnerIPC      bool
	onOwnerHost        func(*ownerRuntimeHost)
}

type ownerLinkLoop struct {
	native             string
	cfg                config
	st                 *store.Store
	lock               *statelock.Lock
	ownerHost          *ownerRuntimeHost
	logger             *slog.Logger
	updater            *daemonUpdater
	lookupEnv          func(string) (string, bool)
	hooks              serveHooks
	onceFirstOnline    func()
	localReadyDone     bool
	standbyUntilReload bool
	lastStandbyGen     uint64
}

// RoundTrip implements http.RoundTripper.
func (t credentialTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", "Bearer "+t.token)
	return t.next.RoundTrip(req)
}

func daemonContext() (context.Context, context.CancelFunc) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	// A second signal ends the process even if the shutdown stalls.
	context.AfterFunc(ctx, stop)
	return ctx, stop
}

func runDaemon(args []string, stdin *os.File, stderr io.Writer, lookupEnv func(string) (string, bool)) int {
	native := installedExecutable()
	if native == "" && !directEntry() {
		return refuseInstallation(stderr)
	}
	if native != "" && len(args) == 0 && !isPipeStdin(stdin) {
		return runRegisteredForeground(native, stderr, lookupEnv)
	}
	cfg, fromPipe, err := startupConfig(native, args, stdin, stderr, lookupEnv)
	if errors.Is(err, flag.ErrHelp) {
		return clikit.ExitOK
	}
	if err != nil {
		return daemonFailure(stderr, err)
	}
	ctx, stop := daemonContext()
	defer stop()
	policy := resolveRunPolicy(ctx, native, args, fromPipe)
	if err = checkManualRunNoActiveUpdate(policy, cfg); err != nil {
		return daemonFailure(stderr, err)
	}
	return serveWithUpdatesContext(ctx, native, policy, !fromPipe && native != "", cfg, stderr, lookupEnv)
}

func checkManualRunNoActiveUpdate(policy runPolicy, cfg config) error {
	if !defaultHostingOps().nonSystemd || policy.mode != hostingModeForeground || cfg.workspaceID == "" || cfg.stateDir == "" {
		return nil
	}
	serviceDir, err := defaultServiceDir()
	if err != nil {
		return nil
	}
	canonicalDir, err := canonicalWorkspaceStateDir(serviceDir, cfg.workspaceID)
	if err != nil {
		return nil
	}
	if filepath.Clean(cfg.stateDir) != filepath.Clean(canonicalDir) && !sameDirectory(cfg.stateDir, canonicalDir) {
		return nil
	}
	exists, err := isExclusiveRegistrationDir(serviceDir)
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	root, err := openVerifiedServiceRootReadOnly(serviceDir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return checkNoActiveUpdate(root)
}

func isPipeStdin(stdin *os.File) bool {
	if stdin == nil {
		return false
	}
	info, err := stdin.Stat()
	return err == nil && info.Mode()&os.ModeNamedPipe != 0
}

func runRegisteredForeground(native string, stderr io.Writer, lookupEnv func(string) (string, bool)) int {
	if !clientcmd.PersonalAccount() {
		return daemonFailure(stderr, clikit.Configf("run the paired machine from your unelevated user account"))
	}
	if !clientcmd.CleanEnvironment() {
		return daemonFailure(stderr, clikit.Configf("saved credentials require a clean environment outside a tool session"))
	}
	if err := checkMachineHome(); err != nil {
		return daemonFailure(stderr, err)
	}
	ctx, stop := daemonContext()
	defer stop()
	serviceDir, dirErr := ensureOwnerOnlyServiceDir()
	if dirErr == nil {
		ownerOnly, regErr := canRunOwnerOnlyRegistration(serviceDir)
		if regErr == nil && ownerOnly {
			return runOwnerOnlyForeground(ctx, serviceDir, stderr)
		}
	}
	r, err := loadVerifiedSavedRegistration(native)
	if err != nil {
		return daemonFailure(stderr, err)
	}
	cfg, err := buildRegisteredConfig(ctx, native, r)
	if err != nil {
		return daemonFailure(stderr, err)
	}
	ops := defaultHostingOps()
	if !ops.nonSystemd {
		return serveWithUpdatesContext(ctx, native, runPolicy{mode: hostingModeForeground, update: updatePolicyManual}, true, cfg, stderr, lookupEnv)
	}
	return runLinuxRegisteredForeground(ctx, native, r, cfg, stderr, lookupEnv)
}

func runLinuxRegisteredForeground(ctx context.Context, native string, r registration, cfg config, stderr io.Writer, lookupEnv func(string) (string, bool)) int {
	local, err := localInstallation(native)
	if err != nil {
		return daemonFailure(stderr, err)
	}
	defer local.close()
	if err = local.runForegroundWithSavedConfig(ctx, r, cfg, stderr, lookupEnv); err != nil {
		return daemonFailure(stderr, err)
	}
	return clikit.ExitOK
}

func (i *installation) runForegroundWithSavedConfig(ctx context.Context, r registration, cfg config, stderr io.Writer, lookupEnv func(string) (string, bool)) error {
	if err := checkNoActiveUpdate(i.root); err != nil {
		return err
	}
	res := i.resolveHosting(ctx, r, true)
	if res.conflict != nil {
		return res.conflict
	}
	if res.foreign {
		return clikit.Configf("existing hosting belongs to another installation")
	}
	switch res.mode {
	case hostingModeSystemd, hostingModeDetached:
		return clikit.ConfigWithHint(
			fmt.Sprintf("cannot start foreground daemon while %s hosting is registered", res.mode),
			"Run memoh daemon unregister first to switch to foreground execution.",
		)
	case hostingModeForeground:
		state, _, inspectErr := i.inspectResolved(ctx, res)
		if state != instanceStateStopped {
			if inspectErr != nil && state == instanceStateUnknown {
				return inspectErr
			}
			return clikit.Configf("a foreground daemon instance is already active")
		}
	case hostingModeUnmanaged:
	default:
		return clikit.Configf("cannot verify current hosting state")
	}
	return i.startForegroundInstance(ctx, r, cfg, stderr, lookupEnv)
}

func (i *installation) startForegroundInstance(ctx context.Context, r registration, cfg config, stderr io.Writer, lookupEnv func(string) (string, bool)) error {
	wsDir, err := canonicalWorkspaceStateDir(i.root.Name(), r.Workspace)
	if err != nil {
		return err
	}
	if lockState, _, _, lockErr := i.hosting.checkLock(wsDir); lockErr != nil || lockState != lockProbeFree {
		return clikit.Configf("workspace state lock is already held or unverifiable")
	}
	instanceID, err := newInstanceID()
	if err != nil {
		return clikit.Configf("cannot generate foreground instance identifier")
	}
	hostRec := hostingRecord{
		Schema:     runtimeRecordSchema,
		Mode:       hostingModeForeground,
		Workspace:  r.Workspace,
		Connector:  r.Connector,
		Workdir:    r.Workdir,
		Launcher:   i.launcher,
		Phase:      hostingPhaseStarting,
		InstanceID: instanceID,
	}
	if err = writeHostingRecord(i.root, hostRec); err != nil {
		return err
	}
	if i.hosting.runForeground == nil {
		return clikit.Configf("foreground hosting runner is unavailable")
	}
	return i.hosting.runForeground(ctx, i, r, cfg, instanceID, stderr, lookupEnv)
}

func serveWithUpdatesContext(ctx context.Context, native string, policy runPolicy, recordManual bool, cfg config, stderr io.Writer, lookupEnv func(string) (string, bool)) int {
	updater := openDaemonUpdater(native, policy.update, lookupEnv)
	defer updater.close()
	updater.startPeriodic(ctx)

	logger := slog.New(slog.NewTextHandler(stderr, nil))
	hooks := manualUpdateServeHooks(updater, recordManual, policy.mode)
	for {
		err := serveWithHooks(ctx, native, cfg, logger, updater, lookupEnv, hooks)
		if err == nil {
			return clikit.ExitOK
		}
		if errors.Is(err, daemon.ErrLocalUpdateDrain) && updater != nil {
			if code, done := handlePeriodicUpdateDrain(ctx, updater, stderr); done {
				return code
			}
			continue
		}
		if required, ok := errors.AsType[*clientversion.RequiredError](err); ok && required != nil {
			if ctx.Err() != nil {
				return clikit.ExitOK
			}
			if updater == nil {
				_, _ = fmt.Fprintln(stderr, "memoh: server requires a newer client; download and run the official installer for your platform")
				return clikit.ExitUnavailable
			}
			return updater.handleMandatory(ctx, required.Minimum, stderr)
		}
		return daemonFailure(stderr, err)
	}
}

func handlePeriodicUpdateDrain(ctx context.Context, updater *daemonUpdater, stderr io.Writer) (int, bool) {
	if ctx.Err() != nil {
		return clikit.ExitOK, true
	}
	updater.stopPeriodic()
	if plan, ok := updater.takePlan(); ok {
		handoffErr := updater.handoff(ctx, plan)
		if handoffErr == nil {
			return clikit.ExitOK, true
		}
		if errors.Is(handoffErr, errHandoffUncertain) {
			_, _ = fmt.Fprintf(stderr, "memohd: scheduled update handoff uncertain (%s)\n", handoffErr)
			return clikit.ExitUnavailable, true
		}
		_, _ = fmt.Fprintf(stderr, "memohd: scheduled update deferred (%s)\n", handoffErr)
	}
	updater.resetDrain()
	updater.startPeriodic(ctx)
	return 0, false
}

func daemonFailure(stderr io.Writer, err error) int {
	if errors.Is(err, upstream.ErrRevoked) {
		_, _ = fmt.Fprintln(stderr, "memoh: machine credential revoked; authorize this machine again")
		return clikit.ExitNoPerm
	}
	if errors.Is(err, upstream.ErrUnauthorized) {
		_, _ = fmt.Fprintln(stderr, "memoh: machine credential rejected; check the registration and authorize this machine again")
		return clikit.ExitNoPerm
	}
	return commandFailure(stderr, "memohd", err)
}

func commandFailure(stderr io.Writer, command string, err error) int {
	_, _ = fmt.Fprintf(stderr, "%s: %v\n", command, err)
	if hint := hintOf(err); hint != "" {
		_, _ = fmt.Fprintf(stderr, "hint: %s\n", hint)
	}
	return exitCode(err)
}

func manualUpdateServeHooks(updater *daemonUpdater, recordManual bool, mode hostingMode) serveHooks {
	if updater != nil || !recordManual {
		return serveHooks{}
	}
	serviceDir, err := defaultServiceDir()
	if err != nil {
		return serveHooks{}
	}
	return serveHooks{
		onManualRequired: func(minimum uint64, lockStillHeld func() bool) {
			recordManualUpdateRequiredIfOwned(serviceDir, "", mode, minimum, lockStillHeld)
		},
	}
}

// serve runs the daemon until ctx ends or it cannot continue.
func serve(ctx context.Context, native string, cfg config, logger *slog.Logger, updater *daemonUpdater, lookupEnv func(string) (string, bool)) error {
	return serveWithHooks(ctx, native, cfg, logger, updater, lookupEnv, serveHooks{})
}

func serveWithHooks(ctx context.Context, native string, cfg config, logger *slog.Logger, updater *daemonUpdater, lookupEnv func(string) (string, bool), hooks serveHooks) (result error) {
	if err := os.MkdirAll(cfg.stateDir, 0o700); err != nil {
		return fmt.Errorf("create state directory: %w", err)
	}
	lock, err := statelock.Acquire(cfg.stateDir)
	if err != nil {
		return err
	}
	defer func() {
		result = afterClose(result, lock.Release())
	}()
	return serveWithHeldLock(ctx, native, cfg, lock, logger, updater, lookupEnv, hooks)
}

func serveWithHeldLock(ctx context.Context, native string, cfg config, lock *statelock.Lock, logger *slog.Logger, updater *daemonUpdater, lookupEnv func(string) (string, bool), hooks serveHooks) (result error) {
	if cfg.savedRegistration {
		if err := revalidateSavedRegistration(native, cfg); err != nil {
			return err
		}
	}
	ownerHost, closeOwner, err := startOptionalOwnerHost(ctx, cfg, logger, hooks)
	if err != nil {
		return err
	}
	defer func() {
		result = afterClose(result, closeOwner())
	}()
	st, err := store.Open(cfg.stateDir, cfg.profilePath)
	if err != nil {
		return err
	}
	defer func() {
		result = afterClose(result, st.Close())
	}()
	if ownerHost != nil {
		loop := &ownerLinkLoop{
			native:          native,
			cfg:             cfg,
			st:              st,
			lock:            lock,
			ownerHost:       ownerHost,
			logger:          logger,
			updater:         updater,
			lookupEnv:       lookupEnv,
			hooks:           hooks,
			onceFirstOnline: combineOnReadyCallbacks(setupConfirmation(cfg), hooks.onFirstOnline),
		}
		err = loop.run(ctx)
	} else {
		dCfg := buildDaemonConfig(native, cfg, st, lock, nil, logger, updater, lookupEnv, hooks)
		err = daemon.New(dCfg).Run(ctx)
	}
	finishServeCallbacks(ctx, cfg.stateDir, lock, err, hooks)
	if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
		return nil
	}
	return err
}

func (l *ownerLinkLoop) run(ctx context.Context) error {
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		reloadGen, reloadCh := l.ownerHost.LinkBindingState()
		if l.standbyUntilReload && reloadGen == l.lastStandbyGen {
			if err := l.waitStandby(ctx, reloadCh); err != nil {
				return err
			}
			continue
		}
		if binding, ok := resolveOwnerLinkBinding(l.ownerHost, l.cfg.apiServer, l.cfg.server, l.cfg.workspaceID); ok {
			if done, err := l.runNativeLink(ctx, binding, reloadGen, reloadCh); done {
				return err
			}
			continue
		}
		if l.ownerHost.Service().LinkMigrated() || l.cfg.token == "" {
			if err := l.waitStandby(ctx, reloadCh); err != nil {
				return err
			}
			continue
		}
		if done, err := l.runLegacyStatic(ctx, reloadCh); done {
			return err
		}
	}
}

func (l *ownerLinkLoop) runNativeLink(ctx context.Context, binding ownerauth.LinkBinding, reloadGen uint64, reloadCh <-chan struct{}) (bool, error) {
	l.standbyUntilReload = false
	stopCh := l.ownerHost.AuthStopChan()
	linkClient := newOwnerLinkClient(l.cfg.server, l.ownerHost.Service(), binding.CredentialID, stopCh)
	nativeReady := nativeLinkAckCallback(l.cfg, binding.CredentialID)
	reloaded, runErr := l.runDaemonOnce(ctx, linkClient, stopCh, reloadCh, nativeReady)
	if ctx.Err() != nil {
		return true, ctx.Err()
	}
	if reloaded {
		return false, nil
	}
	if errors.Is(runErr, upstream.ErrRevoked) || errors.Is(runErr, upstream.ErrUnauthorized) {
		l.standbyUntilReload = true
		l.lastStandbyGen = reloadGen
		return false, nil
	}
	return true, runErr
}

func (l *ownerLinkLoop) runLegacyStatic(ctx context.Context, reloadCh <-chan struct{}) (bool, error) {
	reloaded, runErr := l.runDaemonOnce(ctx, newClient(l.cfg), nil, reloadCh, nil)
	if ctx.Err() != nil {
		return true, ctx.Err()
	}
	if reloaded {
		return false, nil
	}
	if errors.Is(runErr, upstream.ErrRevoked) || errors.Is(runErr, upstream.ErrUnauthorized) {
		if l.waitForPendingBind(ctx, reloadCh) {
			return false, nil
		}
		if ctx.Err() != nil {
			return true, ctx.Err()
		}
	}
	return true, runErr
}

func (l *ownerLinkLoop) waitStandby(ctx context.Context, reloadCh <-chan struct{}) error {
	if err := l.ensureLocalReady(ctx); err != nil {
		return err
	}
	var drainCh <-chan struct{}
	if l.updater != nil {
		drainCh = l.updater.drainChan()
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-reloadCh:
		l.standbyUntilReload = false
		return nil
	case <-drainCh:
		return daemon.ErrLocalUpdateDrain
	}
}

func (l *ownerLinkLoop) ensureLocalReady(ctx context.Context) error {
	if l.localReadyDone {
		return nil
	}
	if l.updater != nil && !l.hooks.skipStartupReceipt {
		l.updater.recordStartupReceipt()
	}
	if l.hooks.onLocalReadyErr != nil {
		if err := l.hooks.onLocalReadyErr(ctx, l.lock); err != nil {
			return err
		}
	}
	l.localReadyDone = true
	return nil
}

func (l *ownerLinkLoop) waitForPendingBind(ctx context.Context, reloadCh <-chan struct{}) bool {
	if l.ownerHost.Service().Mode() != owneripc.ModeActive {
		return false
	}
	timer := time.NewTimer(linkBindGraceWindow)
	defer timer.Stop()
	select {
	case <-reloadCh:
		return true
	case <-ctx.Done():
		return false
	case <-timer.C:
		return false
	}
}

func (l *ownerLinkLoop) runDaemonOnce(
	ctx context.Context,
	linkClient *connectrpc.Client,
	authStopCh, reloadCh <-chan struct{},
	extraOnReady func(),
) (bool, error) {
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	var reloaded atomic.Bool
	stopWatch := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-reloadCh:
			reloaded.Store(true)
			cancelRun()
		case <-stopWatch:
		case <-runCtx.Done():
		}
	}()
	dCfg := l.buildConfig(linkClient, authStopCh, extraOnReady)
	err := daemon.New(dCfg).Run(runCtx)
	close(stopWatch)
	<-watchDone
	return reloaded.Load(), err
}

func (l *ownerLinkLoop) buildConfig(linkClient *connectrpc.Client, authStopCh <-chan struct{}, extraOnReady func()) daemon.Config {
	dialer := upstreamconnect.NewDialer(linkClient, l.cfg.workspaceID)
	dialer.OnReady = combineOnReadyCallbacks(l.onceFirstOnline, extraOnReady)
	dCfg := daemon.Config{
		WorkDir:        l.cfg.workdir,
		FileRoot:       l.cfg.fileRoot,
		ProfilePath:    l.cfg.profilePath,
		PrivateDirs:    privateFileDirs(l.native, l.cfg, l.lookupEnv),
		StateDir:       l.cfg.stateDir,
		ServerURL:      l.cfg.server,
		Store:          l.st,
		Dialer:         dialer,
		WorkspaceID:    l.cfg.workspaceID,
		Logger:         l.logger,
		AuthStopSignal: authStopCh,
	}
	if l.updater != nil {
		dCfg.DrainSignal = l.updater.drainChan()
	}
	if !l.localReadyDone {
		if l.updater != nil && !l.hooks.skipStartupReceipt {
			dCfg.OnLocalReady = l.updater.recordStartupReceipt
		}
		dCfg.OnLocalReadyErr = func(readyCtx context.Context) error {
			if l.hooks.onLocalReadyErr != nil {
				if err := l.hooks.onLocalReadyErr(readyCtx, l.lock); err != nil {
					return err
				}
			}
			l.localReadyDone = true
			return nil
		}
	}
	return dCfg
}

func startOptionalOwnerHost(ctx context.Context, cfg config, logger *slog.Logger, hooks serveHooks) (*ownerRuntimeHost, func() error, error) {
	if !validateOwnerLinkConfig(cfg) {
		return nil, func() error { return nil }, nil
	}
	var localWS *owneripc.LocalWorkspaceInfo
	if cfg.workspaceID != "" && cfg.apiServer != "" && cfg.server != "" {
		localWS = &owneripc.LocalWorkspaceInfo{
			WorkspaceID:   cfg.workspaceID,
			APIBase:       cfg.apiServer,
			ConnectorBase: cfg.server,
		}
	}
	ownerHost, err := acquireOwnerRuntime(ownerRuntimeConfig{
		serviceDir:     cfg.serviceDir,
		instanceID:     hooks.ownerInstanceID,
		defaultServer:  cfg.apiServer,
		localWorkspace: localWS,
		remote:         hooks.ownerRemote,
		logger:         logger,
	})
	if err != nil {
		return nil, nil, formatOwnerLockConflict(err)
	}
	if hooks.onOwnerHost != nil {
		hooks.onOwnerHost(ownerHost)
	}
	if !hooks.deferOwnerIPC {
		if pubErr := publishOwnerIPC(ownerHost, nil); pubErr != nil { //nolint:contextcheck // owneripc.StartServer binds the local Unix socket/pipe synchronously without a context parameter.
			return nil, nil, errors.Join(fmt.Errorf("publish owner ipc: %w", pubErr), ownerHost.Close(ctx))
		}
	}
	return ownerHost, func() error { return ownerHost.Close(ctx) }, nil
}

func revalidateSavedRegistration(launcher string, cfg config) error {
	serviceDir := cfg.serviceDir
	if serviceDir == "" {
		var err error
		serviceDir, err = defaultServiceDir()
		if err != nil {
			return err
		}
	}
	r, ok, err := readSavedRegistration(serviceDir)
	if err != nil {
		return err
	}
	if ok && r.legacyNoFilesDisabled {
		return legacyNoFilesError(launcher, r)
	}
	if !ok || r.Workspace == "" {
		return clikit.ConfigWithHint("no confirmed local registration", startupHint)
	}
	return matchSavedRegistration(cfg, r)
}

func buildDaemonConfig(
	native string,
	cfg config,
	st *store.Store,
	lock *statelock.Lock,
	ownerHost *ownerRuntimeHost,
	logger *slog.Logger,
	updater *daemonUpdater,
	lookupEnv func(string) (string, bool),
	hooks serveHooks,
) daemon.Config {
	linkClient, authStopCh, _ := newLinkClientForRun(cfg, ownerHost)
	dialer := upstreamconnect.NewDialer(linkClient, cfg.workspaceID)
	dialer.OnReady = combineOnReadyCallbacks(setupConfirmation(cfg), hooks.onFirstOnline)
	dCfg := daemon.Config{
		WorkDir:        cfg.workdir,
		FileRoot:       cfg.fileRoot,
		ProfilePath:    cfg.profilePath,
		PrivateDirs:    privateFileDirs(native, cfg, lookupEnv),
		StateDir:       cfg.stateDir,
		ServerURL:      cfg.server,
		Store:          st,
		Dialer:         dialer,
		WorkspaceID:    cfg.workspaceID,
		Logger:         logger,
		AuthStopSignal: authStopCh,
	}
	if updater != nil {
		dCfg.DrainSignal = updater.drainChan()
		if !hooks.skipStartupReceipt {
			dCfg.OnLocalReady = updater.recordStartupReceipt
		}
	}
	if hooks.onLocalReadyErr != nil {
		dCfg.OnLocalReadyErr = func(readyCtx context.Context) error {
			return hooks.onLocalReadyErr(readyCtx, lock)
		}
	}
	return dCfg
}

func combineOnReadyCallbacks(primary, extra func()) func() {
	if extra == nil {
		return primary
	}
	onceExtra := sync.OnceFunc(extra)
	if primary == nil {
		return onceExtra
	}
	return sync.OnceFunc(func() {
		primary()
		onceExtra()
	})
}

func finishServeCallbacks(ctx context.Context, stateDir string, lock *statelock.Lock, err error, hooks serveHooks) {
	lockPath := filepath.Join(stateDir, statelock.FileName)
	lockStillHeld := func() bool {
		info, statErr := os.Lstat(lockPath)
		return statErr == nil && lock.Matches(info)
	}
	if required, ok := errors.AsType[*clientversion.RequiredError](err); ok && required != nil && ctx.Err() == nil && hooks.onManualRequired != nil {
		hooks.onManualRequired(required.Minimum, lockStillHeld)
	}
	if hooks.onExit != nil {
		hooks.onExit(err)
	}
}

func privateFileDirs(native string, cfg config, lookupEnv func(string) (string, bool)) []string {
	return managedPrivateFileDirs(native, "", cfg.stateDir, cfg.workspaceID, lookupEnv)
}

func managedPrivateFileDirs(native, serviceRoot, stateDir, workspaceID string, lookupEnv func(string) (string, bool)) []string {
	var dirs []string
	dirs = appendPrivateDir(dirs, launcherPrivateDir(native))
	if serviceRoot != "" {
		dirs = appendPrivateDir(dirs, serviceRoot)
	} else if serviceDir, err := defaultServiceDir(); err == nil {
		dirs = appendPrivateDir(dirs, serviceDir)
	}
	if stateDir != "" && workspaceID != "" && filepath.Base(stateDir) == workspaceID {
		dirs = appendPrivateDir(dirs, filepath.Dir(stateDir))
	}
	if def := service.ServiceDefPath(); def != "" {
		dirs = appendPrivateDir(dirs, filepath.Dir(def))
	}
	dirs = appendPrivateDir(dirs, cliConfigDir(lookupEnv))
	return dirs
}

func launcherPrivateDir(native string) string {
	launcher := native
	if launcher == "" {
		exe, err := os.Executable()
		if err != nil {
			return ""
		}
		launcher = exe
	}
	if !filepath.IsAbs(launcher) {
		return ""
	}
	return filepath.Dir(launcher)
}

func cliConfigDir(lookupEnv func(string) (string, bool)) string {
	getenv := func(name string) string {
		if lookupEnv == nil {
			return ""
		}
		value, _ := lookupEnv(name)
		return value
	}
	cliStore, err := clikit.NewStore("memoh", getenv)
	if err != nil {
		return ""
	}
	return filepath.Dir(cliStore.Path)
}

func appendPrivateDir(dirs []string, dir string) []string {
	if dir == "" || !filepath.IsAbs(dir) {
		return dirs
	}
	clean := filepath.Clean(dir)
	if clean == filepath.Dir(clean) || isCurrentUserHome(clean) || slices.Contains(dirs, clean) {
		return dirs
	}
	return append(dirs, clean)
}

func isCurrentUserHome(dir string) bool {
	info, err := os.Stat(dir)
	return err == nil && trustedpath.IsUserHome(info)
}

// Failed cleanup must block a handoff without masking revocation or takeover.
func afterClose(result, closeErr error) error {
	if closeErr == nil {
		return result
	}
	if _, required := errors.AsType[*clientversion.RequiredError](result); required || errors.Is(result, daemon.ErrLocalUpdateDrain) {
		return fmt.Errorf("close daemon state before update: %w", closeErr)
	}
	return errors.Join(result, closeErr)
}

func newClient(cfg config) *connectrpc.Client {
	client := &http.Client{
		Timeout:   requestTimeout,
		Transport: credentialTransport{next: newTransport(cfg.server), token: cfg.token},
		// Following a redirect would send the credential to another server.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return connectrpc.NewClient(connecthttp.NewTransport(client, cfg.server, connecthttp.WithWebSocket()))
}

// newTransport returns a cloned transport with TLS 1.3 and Go's standard hybrid
// post-quantum key exchange policy enforced for HTTPS servers. A server reached
// without TLS is on this machine, and its traffic must not go to a proxy: the
// proxy would receive the credential in cleartext.
func newTransport(server string) http.RoundTripper {
	rt := clikit.NewTransport(server)
	tr, ok := rt.(*http.Transport)
	if !ok {
		return rt
	}
	if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(server)), "https://") {
		tr.Proxy = nil
		if service.LocalOrigin(server) {
			tr.DialContext = (&net.Dialer{Timeout: requestTimeout, Control: loopbackOnly}).DialContext
		}
	}
	return tr
}

func hintOf(err error) string {
	if errors.Is(err, store.ErrNotEmpty) {
		return "back up the existing data and choose an empty directory with --state-dir"
	}
	if errors.Is(err, selfupdate.ErrInstallationInvalid) {
		return "reinstall memoh using the official installer and run memoh daemon register"
	}
	if e, ok := errors.AsType[*clikit.ConfigError](err); ok {
		return e.Hint
	}
	return ""
}

func exitCode(err error) int {
	switch {
	case errors.Is(err, upstream.ErrRevoked), errors.Is(err, upstream.ErrUnauthorized):
		return clikit.ExitNoPerm
	case errors.Is(err, upstream.ErrSuperseded):
		return clikit.ExitDataErr
	case errors.Is(err, upstream.ErrIncompatible):
		return clikit.ExitUnavailable
	case errors.Is(err, statelock.ErrHeld), errors.Is(err, store.ErrIdentityMismatch), errors.Is(err, store.ErrNotEmpty):
		return clikit.ExitConfig
	default:
		return clikit.ExitCode(err)
	}
}
