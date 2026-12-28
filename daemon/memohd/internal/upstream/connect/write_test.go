//go:build linux || darwin

package connect_test

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"uuid"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream"
)

type dropReply struct {
	upstream.Dialer
	server *testLinkServer
	armed  atomic.Bool
	spawns atomic.Int32
}

type droppingConn struct {
	upstream.Conn
	drop *dropReply
}

func (d *dropReply) Dial(ctx context.Context, instanceID string) (upstream.Conn, error) {
	c, err := d.Dialer.Dial(ctx, instanceID)
	if err != nil {
		return nil, err
	}
	return droppingConn{Conn: c, drop: d}, nil
}

func (c droppingConn) Recv(ctx context.Context) (upstream.Command, error) {
	cmd, err := c.Conn.Recv(ctx)
	if err == nil && cmd.Kind == upstream.CommandSpawn {
		c.drop.spawns.Add(1)
	}
	return cmd, err
}

func (c droppingConn) Reply(ctx context.Context, reply upstream.Reply) error {
	if reply.Status == upstream.ReplyOK && c.drop.armed.CompareAndSwap(true, false) {
		c.drop.server.SetOffline(true)
		return upstream.ErrClosed
	}
	return c.Conn.Reply(ctx, reply)
}

func TestAppliedWriteSurvivesALostReplyAndReconnect(t *testing.T) {
	t.Parallel()
	srv := newTestLinkServer(t)
	dialer := &dropReply{Dialer: srv.NewDialer(), server: srv}
	stop := runWithDialer(t, srv.testWorkspace, t.TempDir(), dialer)
	defer stop()
	srv.AwaitRoute(t, srv.WorkspaceID)

	marker := filepath.Join(t.TempDir(), "received")
	id := srv.Spawn(t, spawnCommand("", `while read -r line; do [ "$line" = done ] && exit 0; echo "$line" >> '`+marker+`'; done`, nil))
	beforeBoot, _, ok := srv.CurrentBoot(srv.WorkspaceID)
	if !ok {
		t.Fatal("missing active boot")
	}

	write := func(key string, data []byte) (*linkv1.CommandReply, error) {
		return srv.CallCommand(t.Context(), srv.WorkspaceID, &linkv1.Command{
			ExecutionId: id, StartSequence: beforeBoot,
			Operation: &linkv1.Command_WriteStdin{WriteStdin: &linkv1.WriteStdinCommand{WriteId: key, Data: data}},
		})
	}
	key, data := uuid.NewV7().String(), []byte("payload\n")
	dialer.armed.Store(true)
	if _, err := write(key, data); err == nil || dialer.armed.Load() {
		t.Fatalf("write with lost reply = %v, want connection error after dropping reply", err)
	}

	eventually(t, "the shell to receive the first write while disconnected", func() bool {
		seen, readErr := os.ReadFile(marker)
		_, _, online := srv.CurrentBoot(srv.WorkspaceID)
		return !online && readErr == nil && string(seen) == "payload\n"
	})

	srv.SetOffline(false)
	srv.AwaitRoute(t, srv.WorkspaceID)
	afterBoot, _, ok := srv.CurrentBoot(srv.WorkspaceID)
	if !ok || afterBoot != beforeBoot {
		t.Fatalf("boot changed from %d to %d (ok=%t)", beforeBoot, afterBoot, ok)
	}

	reply, err := write(key, data)
	if err != nil || reply.GetStatus() != linkv1.ReplyStatus_REPLY_STATUS_OK {
		t.Fatalf("retry write = (%v, %v), want OK", reply, err)
	}
	reply, err = write(uuid.NewV7().String(), []byte("done\n"))
	if err != nil || reply.GetStatus() != linkv1.ReplyStatus_REPLY_STATUS_OK {
		t.Fatalf("final write = (%v, %v), want OK", reply, err)
	}

	ev := srv.WaitResult(t, id)
	if got := dialer.spawns.Load(); got != 1 {
		t.Fatalf("input retry caused %d spawn deliveries, want one", got)
	}
	if ev.GetResult() != linkv1.ResultKind_RESULT_KIND_EXIT || ev.ExitCode == nil || ev.GetExitCode() != 0 {
		t.Fatalf("shell result = %+v, want exit 0", ev)
	}
	if seen, err := os.ReadFile(marker); err != nil || string(seen) != "payload\n" {
		t.Fatalf("received %q, %v, want one line", seen, err)
	}
}
