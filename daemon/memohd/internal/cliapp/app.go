// Package cliapp implements configuration loading, TLS transport wiring,
// subcommand dispatch, and process lifecycle management for memohd.
package cliapp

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
	"github.com/felinics/memoh/v2/daemon/memohd/internal/daemon"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/quarantine"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/statelock"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/store"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream"
	upstreamconnect "github.com/felinics/memoh/v2/daemon/memohd/internal/upstream/connect"
	kcrypto "github.com/felinics/memoh/v2/server/kernel/crypto"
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

// Run parses arguments, handles signals, and returns the memohd exit code.
func Run(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "quarantine" {
		return quarantine.Run(args[1:], stdout, stderr)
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

// newTransport returns a cloned transport with TLS 1.3 enforced for HTTPS
// servers. A server reached without TLS is on this machine, and its traffic
// must not go to a proxy: the proxy would receive the credential in cleartext.
func newTransport(server string) http.RoundTripper {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return http.DefaultTransport
	}
	tr := base.Clone()
	if strings.HasPrefix(server, "https://") {
		tr.TLSClientConfig = kcrypto.OutboundTLSConfig(kcrypto.TLSOptions{})
		return tr
	}
	tr.Proxy = nil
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
	case errors.Is(err, statelock.ErrHeld), errors.Is(err, store.ErrIdentityMismatch), errors.Is(err, store.ErrUnboundHistory):
		return clikit.ExitConfig
	default:
		return clikit.ExitCode(err)
	}
}
