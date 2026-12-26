//go:build linux || darwin

package daemon_test

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc/proctest"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream/upstreamtest"
)

// evictingConn evicts one channel before its next chunk arrives.
type evictingConn struct {
	upstream.Conn
	server   *upstreamtest.Server
	accepted *atomic.Int64
}

func (c evictingConn) PushOutput(ctx context.Context, chunk upstream.Chunk) (upstream.OutputAck, error) {
	if chunk.TerminalID == "trm_evicted" && chunk.Channel == upstream.ChannelStdout && chunk.Offset > 0 {
		c.server.EvictOutput(chunk.TerminalID, chunk.Channel)
	}
	ack, err := c.Conn.PushOutput(ctx, chunk)
	if chunk.TerminalID == "trm_evicted" && chunk.Channel == upstream.ChannelStdout && ack.Accepted {
		c.accepted.Add(int64(len(chunk.Data)))
	}
	return ack, err
}

func TestRepeatedEvictionDoesNotReplayOutputForever(t *testing.T) {
	t.Parallel()
	srv := upstreamtest.NewServer(firstSeq)
	var accepted atomic.Int64
	dial := dialFunc(func(ctx context.Context, instanceID string) (upstream.Conn, error) {
		conn, err := srv.Dial(ctx, instanceID)
		if err != nil {
			return nil, err
		}
		return evictingConn{Conn: conn, server: srv, accepted: &accepted}, nil
	})
	startDaemon(t, srv, t.TempDir(), daemonOptions{dialer: dial})
	conn := srv.WaitConn(t, 0, settleTimeout)
	const id = "trm_evicted"
	requireStatus(t, conn.Call(t, spawnCmd(id, firstSeq, `printf '%065536d' 0; printf ok >&2`), settleTimeout), upstream.ReplyOK)
	requireResult(t, srv.WaitEvent(t, id, settleTimeout).Result, upstream.Result{Kind: upstream.ResultExit, Output: &upstream.OutputEnd{Stdout: 65536, Stderr: 2}})
	srv.WaitOutput(t, id, upstream.ChannelStderr, "ok", settleTimeout)

	// Wait for one full channel's worth of replays, then observe several
	// more push rounds. A write in progress may leave a short first chunk.
	if !proctest.Eventually(settleTimeout, func() bool { return accepted.Load() >= 1<<20 }) {
		t.Fatal("output did not resume from the server's offset after eviction")
	}
	requireStatus(t, conn.Call(t, spawnCmd("trm_sibling", firstSeq, `printf '%0196608d' 0`), settleTimeout), upstream.ReplyOK)
	srv.WaitOutput(t, "trm_sibling", upstream.ChannelStdout, strings.Repeat("0", 196608), settleTimeout)
	if n := accepted.Load(); n > (1<<20)+(32<<10) {
		t.Fatalf("replayed the same prefix repeatedly: %d accepted bytes", n)
	}
	if got := requireRead(t, conn, id, upstream.ChannelStdout, 65533); !got.Sealed || string(got.Data) != "000" {
		t.Fatalf("output file after eviction = %+v", got)
	}
}
