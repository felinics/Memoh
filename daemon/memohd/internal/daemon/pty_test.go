//go:build linux || darwin

package daemon_test

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc/proctest"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream/upstreamtest"
)

func TestPTYSurvivesReconnectWithoutRepeatingTheCommand(t *testing.T) {
	t.Parallel()
	srv := upstreamtest.NewServer(firstSeq)
	dir := t.TempDir()
	startDaemon(t, srv, dir, daemonOptions{})
	conn := srv.WaitConn(t, 0, settleTimeout)
	marker := filepath.Join(dir, "ran")
	cmd := spawnCmd("trm_pty", firstSeq, `echo run >> "$1"; stty -echo; printf 'ready'; read -r input; printf '%s:' "$input"; stty size; exit 7`, marker)
	cmd.Kind = upstream.CommandSpawnPTY
	cmd.Size = upstream.PTYSize{Rows: 24, Cols: 80}
	requireStatus(t, conn.Call(t, cmd, settleTimeout), upstream.ReplyOK)
	read := upstream.Command{TerminalID: cmd.TerminalID, StartSeq: firstSeq, Kind: upstream.CommandReadViewer}
	next := func() upstream.ViewerDelta {
		t.Helper()
		var got upstream.ViewerDelta
		if !proctest.Eventually(settleTimeout, func() bool {
			reply := conn.Call(t, read, settleTimeout)
			requireStatus(t, reply, upstream.ReplyOK)
			if reply.ViewerDelta == nil {
				return false
			}
			got = *reply.ViewerDelta
			return true
		}) {
			t.Fatalf("no record after %d", read.AfterSeq)
		}
		if got.Seq != read.AfterSeq+1 {
			t.Fatalf("unexpected sequence %d after %d", got.Seq, read.AfterSeq)
		}
		read.AfterSeq = got.Seq
		return got
	}
	if d := next(); d.Size != cmd.Size {
		t.Fatalf("initial size: %+v", d)
	}
	var out strings.Builder
	for out.Len() < len("ready") {
		out.Write(next().Output)
	}
	if out.String() != "ready" {
		t.Fatalf("output before reconnect: %q", out.String())
	}
	conn.Drop()
	conn = srv.WaitConn(t, 1, settleTimeout)
	if !slices.Contains(conn.Hello().Live, cmd.TerminalID) {
		t.Fatal("PTY no longer live on reconnect")
	}
	requireStatus(t, conn.Call(t, cmd, settleTimeout), upstream.ReplyOK)
	requireRanOnce(t, marker)
	idle := conn.Call(t, read, settleTimeout)
	requireStatus(t, idle, upstream.ReplyOK)
	if idle.ViewerDelta != nil {
		t.Fatalf("duplicate spawn reset cursor: %+v", idle.ViewerDelta)
	}
	view := upstream.Command{Kind: upstream.CommandUpdateViewer, TerminalID: cmd.TerminalID, StartSeq: firstSeq, Viewer: upstream.ViewerUpdate{ViewerID: "a", Session: 1, Seq: 1, Size: upstream.PTYSize{Rows: 32, Cols: 96}}}
	requireStatus(t, conn.Call(t, view, settleTimeout), upstream.ReplyOK)
	if d := next(); d.Size != view.Viewer.Size {
		t.Fatalf("resize: %+v", d)
	}
	write := upstream.Command{Kind: upstream.CommandWriteStdin, TerminalID: cmd.TerminalID, StartSeq: firstSeq, Write: upstream.WriteRequest{ID: uuid.NewV7(), Data: []byte("reply\n")}}
	requireStatus(t, conn.Call(t, write, settleTimeout), upstream.ReplyOK)
	requireResult(t, srv.WaitEvent(t, cmd.TerminalID, settleTimeout).Result, upstream.Result{Kind: upstream.ResultExit, ExitCode: 7})
	out.Reset()
	for out.Len() < len("reply:32 96\r\n") {
		out.Write(next().Output)
	}
	if out.String() != "reply:32 96\r\n" {
		t.Fatalf("final PTY output: %q", out.String())
	}
	requireStatus(t, conn.Call(t, read, settleTimeout), upstream.ReplyFinal)
	if srv.OutputPushCount(cmd.TerminalID, upstream.ChannelStdout) != 0 || srv.OutputPushCount(cmd.TerminalID, upstream.ChannelStderr) != 0 {
		t.Fatal("PTY output was pushed as command output")
	}
}

func TestPTYWithoutAReaderRequiresSnapshotAfterOverflow(t *testing.T) {
	t.Parallel()
	srv := upstreamtest.NewServer(firstSeq)
	dir := t.TempDir()
	startDaemon(t, srv, dir, daemonOptions{})
	conn := srv.WaitConn(t, 0, settleTimeout)
	marker := filepath.Join(dir, "done")
	cmd := spawnCmd("trm_busy", firstSeq, `stty raw -echo; dd if=/dev/zero bs=65536 count=32 2>/dev/null; touch "$1"; exec sleep 60`, marker)
	cmd.Kind = upstream.CommandSpawnPTY
	cmd.Size = upstream.PTYSize{Rows: 24, Cols: 80}
	requireStatus(t, conn.Call(t, cmd, settleTimeout), upstream.ReplyOK)
	if !proctest.Eventually(settleTimeout, func() bool { return proctest.Exists(marker) }) {
		t.Fatal("PTY blocked without a viewer")
	}
	read := upstream.Command{TerminalID: cmd.TerminalID, StartSeq: firstSeq, Kind: upstream.CommandReadViewer}
	reply := conn.Call(t, read, settleTimeout)
	requireStatus(t, reply, upstream.ReplySnapshotRequired)
	if reply.ViewerDelta != nil {
		t.Fatal("returned a partial screen after a gap")
	}
	requireStatus(t, conn.Call(t, killCmd(cmd.TerminalID), settleTimeout), upstream.ReplyOK)
	requireResult(t, srv.WaitEvent(t, cmd.TerminalID, settleTimeout).Result, upstream.Result{Kind: upstream.ResultKill})
	requireStatus(t, conn.Call(t, cmd, settleTimeout), upstream.ReplyFinal)
}

func TestPTYRetainsOnlyRecentExitTails(t *testing.T) {
	t.Parallel()
	srv := upstreamtest.NewServer(firstSeq)
	startDaemon(t, srv, t.TempDir(), daemonOptions{})
	conn := srv.WaitConn(t, 0, settleTimeout)
	for i := range 17 {
		id := fmt.Sprintf("trm_tail_%d", i)
		cmd := spawnCmd(id, firstSeq, `printf '%s' "$1"`, id)
		cmd.Kind = upstream.CommandSpawnPTY
		cmd.Size = upstream.PTYSize{Rows: 24, Cols: 80}
		requireStatus(t, conn.Call(t, cmd, settleTimeout), upstream.ReplyOK)
		requireResult(t, srv.WaitEvent(t, id, settleTimeout).Result, upstream.Result{Kind: upstream.ResultExit})
	}
	read := upstream.Command{TerminalID: "trm_tail_0", StartSeq: firstSeq, Kind: upstream.CommandReadViewer, AfterSeq: 1}
	requireStatus(t, conn.Call(t, read, settleTimeout), upstream.ReplyNotFound)
	for _, id := range []string{"trm_tail_1", "trm_tail_16"} {
		read.TerminalID = id
		reply := conn.Call(t, read, settleTimeout)
		requireStatus(t, reply, upstream.ReplyOK)
		if d := reply.ViewerDelta; d == nil || d.Seq != 2 || string(d.Output) != id {
			t.Fatalf("tail of %s: %+v", id, d)
		}
	}
}
