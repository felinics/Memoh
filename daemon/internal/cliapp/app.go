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
	"syscall"
	"time"

	connectrpc "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/clientversion"
	"github.com/felinics/memoh/v2/daemon/internal/daemon"
	"github.com/felinics/memoh/v2/daemon/internal/selfupdate"
	"github.com/felinics/memoh/v2/daemon/internal/service"
	"github.com/felinics/memoh/v2/daemon/internal/statelock"
	"github.com/felinics/memoh/v2/daemon/internal/store"
	"github.com/felinics/memoh/v2/daemon/internal/trustedpath"
	"github.com/felinics/memoh/v2/daemon/internal/upstream"
	upstreamconnect "github.com/felinics/memoh/v2/daemon/internal/upstream/connect"
)

// requestTimeout bounds one exchange with the server; for the link, it
// bounds only the WebSocket handshake.
const requestTimeout = 30 * time.Second

// credentialTransport authenticates every request to the server.
type credentialTransport struct {
	next  http.RoundTripper
	token string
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
	cfg, fromPipe, err := startupConfig(native, args, stdin, stderr, lookupEnv)
	if errors.Is(err, flag.ErrHelp) {
		return clikit.ExitOK
	}
	if err != nil {
		return daemonFailure(stderr, err)
	}
	return serveWithUpdates(native, fromPipe, cfg, stderr, lookupEnv)
}

func serveWithUpdates(native string, fromPipe bool, cfg config, stderr io.Writer, lookupEnv func(string) (string, bool)) int {
	ctx, stop := daemonContext()
	defer stop()
	updater := openDaemonUpdater(native, fromPipe, lookupEnv)
	defer updater.close()
	updater.startPeriodic(ctx)

	logger := slog.New(slog.NewTextHandler(stderr, nil))
	for {
		err := serve(ctx, native, cfg, logger, updater, lookupEnv)
		if err == nil {
			return clikit.ExitOK
		}
		if errors.Is(err, daemon.ErrLocalUpdateDrain) && updater != nil {
			if ctx.Err() != nil {
				return clikit.ExitOK
			}
			if plan, ok := updater.takePlan(); ok {
				handoffErr := updater.handoff(ctx, plan)
				if handoffErr == nil {
					return clikit.ExitOK
				}
				_, _ = fmt.Fprintf(stderr, "memohd: scheduled update deferred (%s)\n", handoffErr)
			}
			updater.resetDrain()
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

// serve runs the daemon until ctx ends or it cannot continue.
func serve(ctx context.Context, native string, cfg config, logger *slog.Logger, updater *daemonUpdater, lookupEnv func(string) (string, bool)) (result error) {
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
	st, err := store.Open(cfg.stateDir, cfg.profilePath)
	if err != nil {
		return err
	}
	defer func() {
		result = afterClose(result, st.Close())
	}()
	dialer := upstreamconnect.NewDialer(newClient(cfg), cfg.workspaceID)
	dialer.OnReady = setupConfirmation(cfg)
	var drainSignal <-chan struct{}
	var onLocalReady func()
	if updater != nil {
		drainSignal = updater.drainChan()
		onLocalReady = updater.recordStartupReceipt
	}
	err = daemon.New(daemon.Config{
		WorkDir:      cfg.workdir,
		FileRoot:     cfg.fileRoot,
		ProfilePath:  cfg.profilePath,
		PrivateDirs:  privateFileDirs(native, cfg, lookupEnv),
		StateDir:     cfg.stateDir,
		ServerURL:    cfg.server,
		Store:        st,
		Dialer:       dialer,
		WorkspaceID:  cfg.workspaceID,
		Logger:       logger,
		DrainSignal:  drainSignal,
		OnLocalReady: onLocalReady,
	}).Run(ctx)
	if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
		return nil
	}
	return err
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
	if _, required := errors.AsType[*clientversion.RequiredError](result); required {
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
