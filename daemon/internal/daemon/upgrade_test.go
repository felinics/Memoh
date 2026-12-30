//go:build linux || darwin

package daemon_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/daemon/internal/clientversion"
	"github.com/felinics/memoh/v2/daemon/internal/execution"
	"github.com/felinics/memoh/v2/daemon/internal/proc"
	"github.com/felinics/memoh/v2/daemon/internal/proc/proctest"
	"github.com/felinics/memoh/v2/daemon/internal/upstream"
	"github.com/felinics/memoh/v2/daemon/internal/upstream/upstreamtest"
)

type upgradeConn struct {
	upstream.Conn
	link    context.Context
	cancel  context.CancelCauseFunc
	sendErr error
}

func (c upgradeConn) Context() context.Context { return c.link }

func (c upgradeConn) SendHello(ctx context.Context, hello upstream.Hello) error {
	if c.sendErr != nil {
		return c.sendErr
	}
	if c.link.Err() != nil {
		return upstream.ErrClosed
	}
	return c.Conn.SendHello(ctx, hello)
}

func (c upgradeConn) Recv(ctx context.Context) (upstream.Command, error) {
	cmd, err := c.Conn.Recv(ctx)
	switch cmd.ID {
	case "upgrade":
		return upstream.Command{}, fmt.Errorf("receive: %w", nextRelease())
	case "buffered":
		c.cancel(nextRelease())
	}
	return cmd, err
}

func nextRelease() *clientversion.RequiredError {
	return &clientversion.RequiredError{Minimum: clientversion.Number() + 1}
}

func upgradeDialer(srv *upstreamtest.Server, duringHello bool) dialFunc {
	return func(ctx context.Context, id string) (upstream.Conn, error) {
		conn, err := srv.Dial(ctx, id)
		if err != nil {
			return nil, err
		}
		link, cancel := context.WithCancelCause(conn.Context())
		if duringHello {
			cancel(nextRelease())
		}
		return upgradeConn{Conn: conn, link: link, cancel: cancel}, nil
	}
}

func waitUpgrade(t *testing.T, r *runningDaemon) {
	t.Helper()
	select {
	case <-r.done:
		err := r.err
		r.stopOnce.Do(func() {
			r.cancel()
			if closeErr := r.st.Close(); closeErr != nil {
				t.Errorf("store.Close: %v", closeErr)
			}
		})
		required, ok := errors.AsType[*clientversion.RequiredError](err)
		if !ok || required == nil || required.Minimum != nextRelease().Minimum || errors.Is(err, upstream.ErrRevoked) || errors.Is(err, upstream.ErrSuperseded) {
			t.Fatalf("Run returned %v, want only the required upgrade", err)
		}
	case <-time.After(settleTimeout):
		t.Fatal("daemon did not finish draining")
	}
}

func TestUpgradeBeforeDispatch(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"identity", "handshake", "hello", "receive"} {
		t.Run(stage, func(t *testing.T) {
			srv := upstreamtest.NewServer(firstSeq)
			var dialer upstream.Dialer
			switch stage {
			case "identity":
				srv.RefuseDials(nextRelease())
				dialer = srv
			case "handshake":
				srv.RefuseDials(nextRelease())
				dialer = dialFunc(srv.Dial)
			default:
				dialer = upgradeDialer(srv, stage == "hello")
			}
			r := startDaemon(t, srv, t.TempDir(), daemonOptions{dialer: dialer})
			if stage == "receive" {
				srv.WaitConn(t, 0, settleTimeout).Send(upstream.Command{ID: "upgrade"})
			}
			waitUpgrade(t, r)
		})
	}
}

func TestStaleMinimumDoesNotRestart(t *testing.T) {
	t.Parallel()
	srv := upstreamtest.NewServer(firstSeq)
	srv.RefuseDials(&clientversion.RequiredError{Minimum: clientversion.Number()})
	err := runOnce(t, srv, t.TempDir(), upstreamtest.DefaultIdentity.WorkspaceID)
	if _, ok := errors.AsType[*clientversion.RequiredError](err); ok || err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("stale refusal must not trigger upgrade or retry: %v", err)
	}
}

func TestConfirmedTerminationWinsConcurrentHelloFailure(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                 string
		cause, sendErr, want error
	}{
		{"revocation", upstream.ErrRevoked, upstream.ErrClosed, upstream.ErrRevoked},
		{"supersession", upstream.ErrSuperseded, upstream.ErrClosed, upstream.ErrSuperseded},
		{"upgrade on send", upstream.ErrRevoked, nextRelease(), upstream.ErrRevoked},
		{"upgrade on receive", nextRelease(), upstream.ErrSuperseded, upstream.ErrSuperseded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := upstreamtest.NewServer(firstSeq)
			dial := dialFunc(func(ctx context.Context, id string) (upstream.Conn, error) {
				conn, err := srv.Dial(ctx, id)
				if err != nil || srv.ConnCount() == 1 {
					return conn, err
				}
				link, cancel := context.WithCancelCause(conn.Context())
				cancel(tc.cause)
				return upgradeConn{Conn: conn, link: link, cancel: cancel, sendErr: tc.sendErr}, nil
			})
			r := startDaemon(t, srv, t.TempDir(), daemonOptions{dialer: dial})
			conn := srv.WaitConn(t, 0, settleTimeout)
			pidFile := filepath.Join(t.TempDir(), "pid")
			cmd := spawnCmd("exec_terminate", `echo $$ > '`+pidFile+`'; exec sleep 60`)
			requireStatus(t, conn.Call(t, cmd, settleTimeout), upstream.ReplyOK)
			pid := proctest.WaitForPID(t, pidFile, settleTimeout)
			conn.Drop()
			select {
			case <-r.done:
				err := r.err
				defer r.stopOnce.Do(func() {
					r.cancel()
					_ = r.st.Close()
				})
				if _, upgrade := errors.AsType[*clientversion.RequiredError](err); upgrade || !errors.Is(err, tc.want) || srv.ConnCount() != 2 {
					t.Fatalf("unexpected end of run: %v after %d dials", err, srv.ConnCount())
				}
				if !proctest.Eventually(settleTimeout, func() bool { return !proctest.Running(t, pid) }) {
					t.Fatal("termination left a live execution")
				}
			case <-time.After(settleTimeout):
				t.Fatal("confirmed termination entered retry or drain")
			}
		})
	}
}

func TestUpgradeDrainsCommandBeforeReopening(t *testing.T) {
	t.Parallel()
	srv := upstreamtest.NewServer(firstSeq)
	dir := t.TempDir()
	gate, marker := filepath.Join(dir, "finish"), filepath.Join(dir, "ran")
	r := startDaemon(t, srv, dir, daemonOptions{dialer: upgradeDialer(srv, false)})
	conn := srv.WaitConn(t, 0, settleTimeout)
	cmd := spawnCmd("exec_active", `echo run >> '`+marker+`'; while [ ! -e '`+gate+`' ]; do sleep 0.02; done; printf final; exit 17`)
	requireStatus(t, conn.Call(t, cmd, settleTimeout), upstream.ReplyOK)
	if !proctest.Eventually(settleTimeout, func() bool { return proctest.Exists(marker) }) {
		t.Fatal("command never started")
	}
	late := killCmd(cmd.ExecutionID)
	late.ID = "buffered"
	conn.Send(late)
	if !proctest.Eventually(settleTimeout, conn.Closed) {
		t.Fatal("link still open during drain")
	}
	if proctest.Eventually(quietWindow, func() bool {
		select {
		case <-r.done:
			return true
		default:
			return srv.ConnCount() > 1
		}
	}) {
		t.Fatal("daemon returned or reconnected before the command finished")
	}
	writeFile(t, gate, "", 0o600)
	waitUpgrade(t, r)
	requireRanOnce(t, marker)

	startDaemon(t, srv, dir, daemonOptions{})
	next := srv.WaitConn(t, 1, settleTimeout)
	if len(next.Hello().Live) != 0 {
		t.Fatalf("reopened with live executions: %v", next.Hello().Live)
	}
}

func TestUpgradeWaitsForPreparingCommand(t *testing.T) {
	t.Parallel()
	srv := upstreamtest.NewServer(firstSeq)
	dir := t.TempDir()
	entered, resume := make(chan struct{}), make(chan struct{})
	start := func(ctx context.Context, spec proc.Spec) (execution.Process, error) {
		close(entered)
		select {
		case <-resume:
			return execution.StartProcess(ctx, spec)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	r := startDaemon(t, srv, dir, daemonOptions{start: start})
	conn := srv.WaitConn(t, 0, settleTimeout)
	conn.Send(spawnCmd("exec_preparing", `exit 19`))
	waitClosed(t, entered, "held process preparation")
	srv.RefuseDials(nextRelease())
	conn.Drop()
	close(resume)
	waitUpgrade(t, r)
}

func TestUpgradeDrainHonorsDaemonCancellation(t *testing.T) {
	t.Parallel()
	srv := upstreamtest.NewServer(firstSeq)
	r := startDaemon(t, srv, t.TempDir(), daemonOptions{dialer: upgradeDialer(srv, false)})
	conn := srv.WaitConn(t, 0, settleTimeout)
	cmd := spawnCmd("exec_cancel", `while [ -d '`+r.dir+`' ]; do sleep 0.02; done`)
	requireStatus(t, conn.Call(t, cmd, settleTimeout), upstream.ReplyOK)
	conn.Send(upstream.Command{ID: "upgrade"})
	if !proctest.Eventually(settleTimeout, conn.Closed) {
		t.Fatal("link still open during drain")
	}
	r.stop()
	if srv.ConnCount() != 1 {
		t.Fatal("daemon reconnected during drain")
	}
}
