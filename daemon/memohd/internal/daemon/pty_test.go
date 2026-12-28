//go:build linux || darwin

package daemon_test

import (
	"bytes"
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc/proctest"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream/upstreamtest"
)

type pausedReplyConn struct {
	upstream.Conn
	resume <-chan struct{}
}

func (c pausedReplyConn) Reply(ctx context.Context, reply upstream.Reply) error {
	if reply.CommandID == "hold-queue" {
		select {
		case <-c.resume:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return c.Conn.Reply(ctx, reply)
}

func TestPTYSurvivesReconnectAndReportsLiveAndOffsetGaps(t *testing.T) {
	t.Parallel()
	srv := upstreamtest.NewServer(firstSeq)
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	startDaemon(t, srv, dir, daemonOptions{})
	conn := srv.WaitConn(t, 0, settleTimeout)

	cmd := spawnCmd("exec_pty", `echo run >> '`+marker+`'; stty -echo; printf 'ready'; read -r input; printf 'got:%s' "$input"; exit 7`)
	requireStatus(t, conn.Call(t, cmd, settleTimeout), upstream.ReplyOK)
	if !proctest.Eventually(settleTimeout, func() bool {
		return strings.Contains(readAllOnce(t, conn, cmd.ExecutionID), "ready")
	}) {
		t.Fatal("missing prompt before disconnect")
	}

	// Same-boot disconnect leaves the terminal running and live in Hello and heartbeats.
	conn.Drop()
	next := srv.WaitConn(t, 1, settleTimeout)
	if next.StartSeq() != firstSeq || !slices.Contains(next.Hello().Live, cmd.ExecutionID) {
		t.Fatalf("reconnect hello missing live terminal: seq=%d live=%v", next.StartSeq(), next.Hello().Live)
	}
	if !slices.Contains(next.LiveSample(), cmd.ExecutionID) {
		t.Fatalf("heartbeat live source missing terminal: %v", next.LiveSample())
	}
	// Duplicate spawn after reconnect must not re-run the script.
	requireStatus(t, next.Call(t, cmd, settleTimeout), upstream.ReplyOK)
	requireRanOnce(t, marker)

	write := upstream.Command{
		Kind:        upstream.CommandWriteStdin,
		ExecutionID: cmd.ExecutionID,
		StartSeq:    firstSeq,
		Write:       upstream.WriteRequest{ID: uuid.NewV7(), Data: []byte("reply\n")},
	}
	requireStatus(t, next.Call(t, write, settleTimeout), upstream.ReplyOK)
	ev := srv.WaitEvent(t, cmd.ExecutionID, settleTimeout)
	requireResult(t, ev.Result, upstream.Result{Kind: upstream.ResultExit, ExitCode: 7, Output: &upstream.OutputEnd{Stdout: 14}})
	if got := readAll(t, next, cmd.ExecutionID); got != "readygot:reply" {
		t.Fatalf("output = %q, want readygot:reply", got)
	}
	if slices.Contains(next.LiveSample(), cmd.ExecutionID) {
		t.Fatalf("finished terminal remained in heartbeat live source: %v", next.LiveSample())
	}
}

func TestPTYOverflowReportsExplicitOffsetGapWithoutBlocking(t *testing.T) {
	t.Parallel()
	srv := upstreamtest.NewServer(firstSeq)
	dir := t.TempDir()
	startDaemon(t, srv, dir, daemonOptions{})
	conn := srv.WaitConn(t, 0, settleTimeout)
	ran := filepath.Join(dir, "ran")
	marker := filepath.Join(dir, "done")
	cmd := spawnCmd("exec_busy", `echo run >> '`+ran+`'; stty raw -echo; dd if=/dev/zero bs=65536 count=24 2>/dev/null; touch '`+marker+`'; exec sleep 60`)
	requireStatus(t, conn.Call(t, cmd, settleTimeout), upstream.ReplyOK)
	if !proctest.Eventually(settleTimeout, func() bool { return proctest.Exists(marker) }) {
		t.Fatal("PTY blocked without a reader")
	}
	reply := conn.Call(t, upstream.Command{
		Kind:        upstream.CommandReadOutput,
		ExecutionID: cmd.ExecutionID,
		StartSeq:    firstSeq,
		Read:        upstream.ReadRequest{Offset: 0, Limit: 64},
	}, settleTimeout)
	requireStatus(t, reply, upstream.ReplyOK)
	if reply.OutputRange == nil || reply.OutputRange.Offset <= 0 || !bytes.Equal(reply.OutputRange.Data, make([]byte, 64)) || reply.OutputRange.EOF {
		t.Fatalf("expected explicit gap past 0, got %+v", reply.OutputRange)
	}
	requireStatus(t, conn.Call(t, killCmd(cmd.ExecutionID), settleTimeout), upstream.ReplyOK)
	ev := srv.WaitEvent(t, cmd.ExecutionID, settleTimeout)
	if ev.Result.Kind != upstream.ResultKill {
		t.Fatalf("expected kill event, got %+v", ev.Result)
	}
	// Replaying the spawn in the same boot never re-runs the killed script.
	requireStatus(t, conn.Call(t, cmd, settleTimeout), upstream.ReplyOK)
	requireRanOnce(t, ran)
	time.Sleep(quietWindow)
	if srv.EventCount(cmd.ExecutionID) != 1 {
		t.Fatalf("expected single FinalEvent, got %d", srv.EventCount(cmd.ExecutionID))
	}
}
