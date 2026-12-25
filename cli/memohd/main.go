// Command memohd runs terminals on the user's machine for one Workspace of a
// server.
//
// It exits with status 0 after a termination signal. When the server revokes
// its credential, it terminates every terminal and exits with status 77; when
// a newer memohd has taken over the Workspace, it does the same and exits with
// status 65. Configuration problems exit with status 78.
package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	connectrpc "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohd/internal/daemon"
	"github.com/felinics/memoh/v2/cli/memohd/internal/proc"
	"github.com/felinics/memoh/v2/cli/memohd/internal/statelock"
	"github.com/felinics/memoh/v2/cli/memohd/internal/store"
	"github.com/felinics/memoh/v2/cli/memohd/internal/upstream"
	upstreamconnect "github.com/felinics/memoh/v2/cli/memohd/internal/upstream/connect"
)

// requestTimeout bounds one exchange with the server; for the link, it
// bounds only the WebSocket handshake.
const requestTimeout = 30 * time.Second

// credentialTransport authenticates every request to the server.
type credentialTransport struct {
	next  http.RoundTripper
	token string
}

func main() {
	// A held process re-executes memohd with the hidden launch subcommand;
	// it must reach RunLaunch before anything else runs.
	if len(os.Args) > 1 && os.Args[1] == proc.LaunchCommand {
		os.Exit(proc.RunLaunch(os.Args[2:]))
	}
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// RoundTrip implements http.RoundTripper.
func (t credentialTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", "Bearer "+t.token)
	return t.next.RoundTrip(req)
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "quarantine" {
		return runQuarantine(args[1:], stdout, stderr)
	}
	cfg, err := loadConfig(args, stderr, os.Getenv)
	if errors.Is(err, flag.ErrHelp) {
		return clikit.ExitOK
	}
	// Commands inherit the environment and must not receive the credential.
	if unsetErr := os.Unsetenv(tokenEnv); err == nil && unsetErr != nil {
		err = fmt.Errorf("remove the credential from the environment: %w", unsetErr)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// A second signal ends the process even if the shutdown stalls.
	context.AfterFunc(ctx, stop)
	if err == nil {
		err = serve(ctx, cfg, slog.New(slog.NewTextHandler(stderr, nil)))
	}
	if err == nil {
		return clikit.ExitOK
	}
	_, _ = fmt.Fprintf(stderr, "memohd: %v\n", err)
	if hint := hintOf(err); hint != "" {
		_, _ = fmt.Fprintf(stderr, "hint: %s\n", hint)
	}
	return exitCode(err)
}

// serve runs the daemon until ctx ends or it cannot continue.
func serve(ctx context.Context, cfg config, logger *slog.Logger) error {
	if err := os.MkdirAll(cfg.stateDir, 0o700); err != nil {
		return fmt.Errorf("create state directory: %w", err)
	}
	lock, err := statelock.Acquire(cfg.stateDir)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Release() }()
	st, err := store.Open(ctx, filepath.Join(cfg.stateDir, daemon.StateFile))
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	dialer := upstreamconnect.NewDialer(newClient(cfg), cfg.workspaceID)
	dialer.SupportsFiles = cfg.fileRoot != ""
	err = daemon.New(daemon.Config{
		WorkDir: cfg.workdir, FileRoot: cfg.fileRoot, ProfilePath: cfg.profilePath,
		Store:          st,
		MaxOutputBytes: cfg.maxOutputBytes, MaxStoredOutputBytes: cfg.maxStoredOutputBytes, OutputRetention: cfg.outputRetention,
		Dialer:                dialer,
		WorkspaceID:           cfg.workspaceID,
		CredentialFingerprint: sha256.Sum256([]byte(cfg.server + "\x00" + cfg.token)),
		OutputDir:             filepath.Join(cfg.stateDir, daemon.OutputDir),
		Logger:                logger,
	}).Run(ctx)
	if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
		return nil
	}
	return err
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

// newTransport returns the default transport. A server reached without TLS is
// on this machine, and its traffic must not go to a proxy: the proxy would
// receive the credential in cleartext.
func newTransport(server string) http.RoundTripper {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok || strings.HasPrefix(server, "https://") {
		return http.DefaultTransport
	}
	direct := base.Clone()
	direct.Proxy = nil
	return direct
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
	case errors.Is(err, statelock.ErrHeld), errors.Is(err, store.ErrIdentityMismatch), errors.Is(err, store.ErrUnboundHistory):
		return clikit.ExitConfig
	default:
		return clikit.ExitCode(err)
	}
}
