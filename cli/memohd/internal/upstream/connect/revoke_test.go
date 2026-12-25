//go:build linux || darwin

package connect_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2/connecthttp"

	"github.com/felinics/memoh/v2/cli/memohd/internal/daemon"
	"github.com/felinics/memoh/v2/cli/memohd/internal/proc/proctest"
	"github.com/felinics/memoh/v2/cli/memohd/internal/store"
	"github.com/felinics/memoh/v2/cli/memohd/internal/upstream"
	upstreamconnect "github.com/felinics/memoh/v2/cli/memohd/internal/upstream/connect"
	"github.com/felinics/memoh/v2/server/domains/workspace/linktest"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

func TestRevokedDaemonTerminatesItsTerminalsAndStops(t *testing.T) {
	srv := linktest.New(t)
	stateDir := t.TempDir()
	done := runDaemon(t, srv, stateDir)
	pidFile := filepath.Join(t.TempDir(), "pid")
	startCommand(t, srv, pidFile)
	pid := proctest.WaitForPID(t, pidFile, 10*time.Second)

	if err := srv.Revoke(t.Context()); err != nil {
		t.Fatalf("RevokeCredential: %v", err)
	}
	requireStoppedAsRevoked(t, done)
	if proctest.Running(t, pid) {
		t.Fatalf("process %d is still running after the revocation", pid)
	}

	// A daemon started later learns the reason from the refused connection.
	requireStoppedAsRevoked(t, runDaemon(t, srv, stateDir))
}

func runDaemon(t *testing.T, srv *linktest.Server, stateDir string) <-chan error {
	t.Helper()
	return runDaemonContext(t.Context(), t, srv, stateDir)
}

// runDaemonUntil runs a daemon and returns a function that stops it, leaving
// its commands running.
func runDaemonUntil(t *testing.T, srv *linktest.Server, stateDir string) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := runDaemonContext(ctx, t, srv, stateDir)
	return func() {
		cancel()
		if err := <-done; err != nil {
			t.Logf("stopped daemon: %v", err)
		}
	}
}

func runDaemonContext(ctx context.Context, t *testing.T, srv *linktest.Server, stateDir string) <-chan error {
	t.Helper()
	st, err := store.Open(ctx, filepath.Join(stateDir, "memohd.db"))
	if err != nil {
		t.Fatalf("open daemon store: %v", err)
	}
	client := rpckit.NewClient(srv.HTTPClient(), srv.URL, connecthttp.WithWebSocket())
	dialer := upstreamconnect.NewDialer(client, srv.WorkspaceID.String())
	dialer.SetHeartbeat(100*time.Millisecond, time.Second)
	d := daemon.New(daemon.Config{
		Store: st, Dialer: dialer, OutputDir: filepath.Join(stateDir, "output"), WorkspaceID: srv.WorkspaceID.String(),
		RedialDelay: 20 * time.Millisecond, OutputPollInterval: 20 * time.Millisecond,
	})
	done := make(chan error, 1)
	go func() {
		err := d.Run(ctx)
		done <- errors.Join(err, st.Close())
	}()
	return done
}

func requireStoppedAsRevoked(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if !errors.Is(err, upstream.ErrRevoked) || strings.Contains(err.Error(), "terminate") {
			t.Fatalf("daemon Run = %v, want only ErrRevoked", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("daemon kept running after its credential was revoked")
	}
}
