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
	"runtime"
	"strings"
	"syscall"
	"time"

	connectrpc "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/daemon"
	"github.com/felinics/memoh/v2/daemon/internal/release"
	"github.com/felinics/memoh/v2/daemon/internal/service"
	"github.com/felinics/memoh/v2/daemon/internal/statelock"
	"github.com/felinics/memoh/v2/daemon/internal/store"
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
	launcher := installedLauncher()
	if launcher == "" && !directEntry() {
		return refuseLauncher(stderr)
	}
	// Every PTY resolves its temporary memoh alias back to this exact image.
	releaseVersion, err := release.HoldVersion()
	if err != nil {
		return refuseLauncher(stderr)
	}
	defer releaseVersion()
	// Pin before waiting for stdin, not just before the first Link probe.
	pinned := service.PinLauncher(launcher)
	if pinned != nil {
		defer pinned.Close()
	}
	cfg, fromPipe, err := startupConfig(launcher, args, stdin, stderr, lookupEnv)
	if errors.Is(err, flag.ErrHelp) {
		return clikit.ExitOK
	}
	if err != nil {
		return daemonFailure(stderr, err)
	}
	if pinned != nil && !service.OutsideProject(launcher, cfg.workdir, cfg.fileRoot) {
		pinned = nil
	}
	// readCredential closed descriptor 0. Reserve it before signal.Notify
	// or another runtime pipe can claim it. Never overwrite an unrelated fd.
	if pinned != nil && fromPipe && runtime.GOOS != "windows" {
		reserved, openErr := os.Open(os.DevNull)
		if openErr != nil {
			return refuseLauncher(stderr)
		}
		defer func() { _ = reserved.Close() }()
		if reserved.Fd() != 0 {
			return refuseLauncher(stderr)
		}
	}
	return serveWithRestart(launcher, pinned, args, cfg, stderr)
}

func serveWithRestart(launcher string, pinned *service.Executable, args []string, cfg config, stderr io.Writer) int {
	ctx, stop := daemonContext()
	defer stop()
	err := serve(ctx, cfg, slog.New(slog.NewTextHandler(stderr, nil)))
	if err == nil {
		return clikit.ExitOK
	}
	if required, ok := errors.AsType[*release.Required](err); ok && required != nil {
		if ctx.Err() != nil {
			return clikit.ExitOK
		}
		stop()
		return restart(launcher, pinned, required.Minimum, args, cfg, stderr)
	}
	return daemonFailure(stderr, err)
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
	_, _ = fmt.Fprintf(stderr, "memohd: %v\n", err)
	if hint := hintOf(err); hint != "" {
		_, _ = fmt.Fprintf(stderr, "hint: %s\n", hint)
	}
	return exitCode(err)
}

// serve runs the daemon until ctx ends or it cannot continue.
func serve(ctx context.Context, cfg config, logger *slog.Logger) (result error) {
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
	st, err := store.Open(cfg.stateDir)
	if err != nil {
		if errors.Is(err, store.ErrLegacyState) {
			return clikit.ConfigWithHint(err.Error(), "back up and move "+cfg.stateDir+" aside, then start memohd with a fresh state directory")
		}
		return err
	}
	defer func() {
		result = afterClose(result, st.Close())
	}()
	dialer := upstreamconnect.NewDialer(newClient(cfg), cfg.workspaceID)
	dialer.SupportsFiles = cfg.fileRoot != ""
	err = daemon.New(daemon.Config{
		WorkDir:     cfg.workdir,
		FileRoot:    cfg.fileRoot,
		ProfilePath: cfg.profilePath,
		StateDir:    cfg.stateDir,
		ServerURL:   cfg.server,
		Store:       st,
		Dialer:      dialer,
		WorkspaceID: cfg.workspaceID,
		Logger:      logger,
	}).Run(ctx)
	if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
		return nil
	}
	return err
}

// Failed cleanup must block a restart without masking revocation or takeover.
func afterClose(result, closeErr error) error {
	if closeErr == nil {
		return result
	}
	if _, required := errors.AsType[*release.Required](result); required {
		return fmt.Errorf("close daemon state before restart: %w", closeErr)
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
	case errors.Is(err, statelock.ErrHeld), errors.Is(err, store.ErrIdentityMismatch), errors.Is(err, store.ErrLegacyState):
		return clikit.ExitConfig
	default:
		return clikit.ExitCode(err)
	}
}
