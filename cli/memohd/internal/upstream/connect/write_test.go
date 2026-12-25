//go:build linux || darwin

package connect_test

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/cli/memohd/internal/upstream"
	"github.com/felinics/memoh/v2/server/domains/workspace/linktest"
)

// dropReply cuts the actual WebSocket immediately before a successful reply.
type dropReply struct {
	upstream.Dialer
	server *linktest.Server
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

// Count wire deliveries before the daemon can deduplicate them.
func (c droppingConn) Recv(ctx context.Context) (upstream.Command, error) {
	cmd, err := c.Conn.Recv(ctx)
	if err == nil && (cmd.Kind == upstream.CommandSpawn || cmd.Kind == upstream.CommandSpawnPTY) {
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
	srv := linktest.New(t)
	dialer := &dropReply{Dialer: newDialer(srv, srv.Workspace), server: srv}
	stop := runWithDialer(t, srv.Workspace, t.TempDir(), dialer)
	defer stop()
	awaitRoute(t, srv)
	marker := filepath.Join(t.TempDir(), "received")
	in := srv.Attempt("/bin/sh", "-c", `while read -r line; do [ "$line" = done ] && exit 0; echo "$line" >> "$0"; done`, marker)
	in.PTY.Rows, in.PTY.Cols = 24, 80
	record, launchErr := srv.API.Launch(srv.Manager(t.Context()), in)
	if launchErr != nil {
		t.Fatal(launchErr)
	}
	id := record.ID.String()
	before, beforeErr := srv.Daemon.CurrentBoot(t.Context(), srv.TenantID, srv.WorkspaceID)
	if beforeErr != nil {
		t.Fatal(beforeErr)
	}
	key, data := uuid.NewV7(), []byte("payload\n")
	dialer.armed.Store(true)
	if got, err := srv.API.SendPTYInput(t.Context(), record, key, data); err != nil || got != "unknown" || dialer.armed.Load() {
		t.Fatalf("write with lost reply = %q, %v, want unknown after dropping the reply", got, err)
	}
	eventually(t, "the shell to receive the first write while disconnected", func() bool {
		seen, readErr := os.ReadFile(marker)
		_, routeErr := srv.Daemon.CurrentBoot(t.Context(), srv.TenantID, srv.WorkspaceID)
		return routeErr != nil && readErr == nil && string(seen) == "payload\n"
	})
	srv.SetOffline(false)
	awaitRoute(t, srv)
	after, afterErr := srv.Daemon.CurrentBoot(t.Context(), srv.TenantID, srv.WorkspaceID)
	if afterErr != nil || after.Sequence != before.Sequence {
		t.Fatalf("boot changed from %d to %d: %v", before.Sequence, after.Sequence, afterErr)
	}
	if got, err := srv.API.SendPTYInput(t.Context(), record, key, data); err != nil || got != "ok" {
		t.Fatalf("retry = %q, %v, want ok", got, err)
	}
	key, data = uuid.NewV7(), []byte("done\n")
	if got, err := srv.API.SendPTYInput(t.Context(), record, key, data); err != nil || got != "ok" {
		t.Fatalf("final write = %q, %v, want ok", got, err)
	}
	waitResult(t, srv, id)
	if got := dialer.spawns.Load(); got != 1 {
		t.Fatalf("input retry caused %d spawn deliveries, want one", got)
	}
	stored, lookupErr := srv.Lookup(t.Context(), id)
	if lookupErr != nil || stored.Result == nil || stored.Result.Result != "exit" || stored.Result.ExitCode == nil || *stored.Result.ExitCode != 0 {
		t.Fatalf("shell result = %+v, %v, want exit 0", stored.Result, lookupErr)
	}
	if seen, err := os.ReadFile(marker); err != nil || string(seen) != "payload\n" {
		t.Fatalf("received %q, %v, want one line", seen, err)
	}
}
