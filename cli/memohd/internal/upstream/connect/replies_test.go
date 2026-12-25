//go:build linux || darwin

package connect_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect/v2/connecthttp"

	"github.com/felinics/memoh/v2/cli/memohd/internal/daemon"
	"github.com/felinics/memoh/v2/cli/memohd/internal/proc/proctest"
	"github.com/felinics/memoh/v2/cli/memohd/internal/store"
	"github.com/felinics/memoh/v2/cli/memohd/internal/upstream"
	upstreamconnect "github.com/felinics/memoh/v2/cli/memohd/internal/upstream/connect"
	"github.com/felinics/memoh/v2/server/domains/workspace/linktest"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

func TestAnswersToEventsAndOutputKeepTheConnection(t *testing.T) {
	srv := linktest.New(t)
	dialer := newDialer(srv, srv.Workspace)
	conn, err := dialer.Dial(t.Context(), "instance")
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = conn.Close() }()
	identity, err := dialer.Identify(t.Context())
	if err != nil || identity != conn.Identity() || identity.WorkspaceID != srv.WorkspaceID.String() {
		t.Fatalf("Identify = (%+v, %v), want the connection's %+v", identity, err, conn.Identity())
	}
	if err = conn.SendHello(t.Context(), upstream.Hello{StartSeq: conn.StartSeq()}); err != nil {
		t.Fatalf("SendHello: %v", err)
	}
	go func() {
		for {
			cmd, recvErr := conn.Recv(t.Context())
			if recvErr != nil {
				return
			}
			_ = conn.Reply(t.Context(), upstream.Reply{CommandID: cmd.ID, Status: upstream.ReplyOK})
		}
	}()
	id := createEventually(t, srv, "true")
	event := func(terminalID, eventID string, result upstream.Result) upstream.Event {
		return upstream.Event{ID: eventID, TerminalID: terminalID, Result: result}
	}
	exit := upstream.Result{Kind: upstream.ResultExit, Output: &upstream.OutputEnd{}}

	unknown := srv.Attempt().TerminalID.String()
	requireRejected(t, conn.PushEvent(t.Context(), event(unknown, "evt_unknown", exit)), upstream.RejectUnavailable)
	_, err = conn.PushOutput(t.Context(), upstream.Chunk{TerminalID: unknown, Channel: upstream.ChannelStdout, Data: []byte("x")})
	requireRejected(t, err, upstream.RejectUnavailable)
	srv.Events.Err = errors.New("outbox unavailable")
	if err := conn.PushEvent(t.Context(), event(id, "evt_exit", exit)); !errors.Is(err, upstream.ErrRetry) {
		t.Fatalf("PushEvent while the server cannot store = %v, want ErrRetry", err)
	}
	srv.Events.Err = nil
	for range 2 {
		if err := conn.PushEvent(t.Context(), event(id, "evt_exit", exit)); err != nil {
			t.Fatalf("PushEvent: %v", err)
		}
	}
	requireRejected(t, conn.PushEvent(t.Context(), event(id, "evt_other", exit)), upstream.RejectConflict)

	// A start failure may quote bytes that are not text, which the server
	// refuses before it can answer the message.
	failed := createEventually(t, srv, "true")
	binary := upstream.Result{Kind: upstream.ResultStartFailed, StartFailure: &upstream.StartFailure{Reason: upstream.FailureOther, Message: "a\x00b\xffc"}}
	if err := conn.PushEvent(t.Context(), event(failed, "evt_binary", binary)); err != nil {
		t.Fatalf("PushEvent with bytes that are not text: %v", err)
	}
	if ack, err := conn.PushOutput(t.Context(), upstream.Chunk{TerminalID: id, Channel: upstream.ChannelStdout, Data: []byte("x")}); err != nil || !ack.Accepted {
		t.Fatalf("PushOutput = (%+v, %v), want accepted", ack, err)
	}
}

func TestStateDirectoryCannotMoveToAnotherWorkspaceButSurvivesRotation(t *testing.T) {
	srv := linktest.New(t)
	other := srv.NewWorkspace(t)
	dir := t.TempDir()
	stop := runDaemonUntilStopped(t, srv, srv.Workspace, dir)
	waitResult(t, srv, createEventually(t, srv, "/bin/sh", "-c", "exit 0"))
	stop()

	st, err := store.Open(t.Context(), filepath.Join(dir, "memohd.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	moved := daemon.New(daemon.Config{Store: st, Dialer: newDialer(srv, other), OutputDir: filepath.Join(dir, "output"), WorkspaceID: other.WorkspaceID.String()})
	if err := moved.Run(t.Context()); !errors.Is(err, store.ErrIdentityMismatch) {
		t.Fatalf("Run with another Workspace = %v, want ErrIdentityMismatch", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	if err := srv.Revoke(t.Context()); err != nil {
		t.Fatalf("RevokeCredential: %v", err)
	}
	stop = runDaemonUntilStopped(t, srv, srv.IssueCredential(t, srv.WorkspaceID), dir)
	defer stop()
	waitResult(t, srv, createEventually(t, srv, "/bin/sh", "-c", "exit 0"))
}

func newDialer(srv *linktest.Server, w linktest.Workspace) *upstreamconnect.Dialer {
	return upstreamconnect.NewDialer(rpckit.NewClient(w.HTTPClient(), srv.URL, connecthttp.WithWebSocket()), w.WorkspaceID.String())
}

// runDaemonUntilStopped runs a daemon and returns a function that stops it
// and waits for it.
func runDaemonUntilStopped(t *testing.T, srv *linktest.Server, w linktest.Workspace, dir string) func() {
	t.Helper()
	return runWithDialer(t, w, dir, newDialer(srv, w))
}

func runWithDialer(t *testing.T, w linktest.Workspace, dir string, dialer upstream.Dialer) func() {
	t.Helper()
	st, err := store.Open(t.Context(), filepath.Join(dir, "memohd.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	d := daemon.New(daemon.Config{
		Store: st, Dialer: dialer, OutputDir: filepath.Join(dir, "output"), WorkspaceID: w.WorkspaceID.String(),
		RedialDelay: 20 * time.Millisecond, OutputPollInterval: 20 * time.Millisecond,
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	return func() {
		t.Helper()
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("daemon Run: %v", err)
		}
		if err := st.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	}
}

// createEventually creates a terminal once a daemon has a route.
func createEventually(t *testing.T, srv *linktest.Server, argv ...string) string {
	t.Helper()
	in := srv.Attempt(argv...)
	id := in.TerminalID.String()
	awaitRoute(t, srv)
	created, err := srv.API.Launch(srv.Manager(t.Context()), in)
	if err != nil || created.ID.String() != id || !created.SpawnMayHaveBeenSent || created.Ref == "" {
		t.Fatalf("CreateTerminal = %+v, %v", created, err)
	}
	stored, err := srv.Lookup(t.Context(), id)
	if err != nil || stored.ID.String() != id || !stored.SpawnMayHaveBeenSent || stored.Ref != created.Ref {
		t.Fatalf("GetTerminal = %+v, %v", stored, err)
	}
	return id
}

func waitResult(t *testing.T, srv *linktest.Server, id string) {
	t.Helper()
	if !proctest.Eventually(10*time.Second, func() bool {
		terminal, err := srv.Lookup(t.Context(), id)
		return err == nil && terminal.Result != nil
	}) {
		t.Fatalf("terminal %s has no result", id)
	}
}

func requireRejected(t *testing.T, err error, want upstream.RejectReason) {
	t.Helper()
	if rejected, ok := errors.AsType[*upstream.RejectedError](err); !ok || rejected.Reason != want {
		t.Fatalf("error = %v, want rejected with %s", err, want)
	}
}

func TestOutputReadBackfillsThePrefixAndSurvivesDisconnect(t *testing.T) {
	t.Run("memory", func(t *testing.T) { checkReadBackfill(t, linktest.New(t), nil) })
	t.Run("redis", func(t *testing.T) {
		client := redistest.Connect(t).NewClient(t)
		checkReadBackfill(t, linktest.NewWithRedisOutput(t, client), nil)
	})
	t.Run("redis unavailable", func(t *testing.T) {
		client := redistest.Connect(t).NewClient(t)
		checkReadBackfill(t, linktest.NewWithRedisOutput(t, client), client.Close)
	})
}

func checkReadBackfill(t *testing.T, srv *linktest.Server, disconnectCache func() error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	conn, err := newDialer(srv, srv.Workspace).Dial(ctx, "instance")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SendHello(ctx, upstream.Hello{StartSeq: conn.StartSeq()}); err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			cmd, err := conn.Recv(ctx)
			if err != nil {
				return
			}
			reply := upstream.Reply{CommandID: cmd.ID, Status: upstream.ReplyOK}
			if cmd.Kind == upstream.CommandReadOutput {
				if cmd.Read.Offset != 2 || cmd.Read.Channel != upstream.ChannelStdout || cmd.Read.Limit != 2 {
					reply.Status = upstream.ReplyError
				} else {
					reply.Output = &upstream.OutputData{Data: []byte("cd")}
				}
			}
			if err := conn.Reply(ctx, reply); err != nil {
				return
			}
		}
	}()
	id := createEventually(t, srv, "true")
	_, actor, _ := openProject(t, srv)
	record, lookupErr := srv.API.LookupProcess(actor, srv.WorkspaceID, srv.Record(t, id).Ref)
	if lookupErr != nil {
		t.Fatal(lookupErr)
	}
	push := func(offset int64, data string, accepted bool, length int64) {
		t.Helper()
		ack, err := conn.PushOutput(ctx, upstream.Chunk{TerminalID: id, Channel: upstream.ChannelStdout, Offset: offset, Data: []byte(data)})
		if err != nil || ack.Accepted != accepted || ack.Length != length {
			t.Fatalf("push at %d = (%+v, %v), want accepted %t and length %d", offset, ack, err, accepted, length)
		}
	}
	read := func(offset int64, limit int32, want string) {
		t.Helper()
		output, err := srv.API.ReadProcessOutput(srv.Manager(ctx), record, "stdout", offset, int64(limit))
		if err != nil || string(output.Data) != want || output.Offset != offset {
			t.Fatalf("read at %d = (%+v, %v), want %q", offset, output, err, want)
		}
	}
	push(0, "ab", true, 2)
	if disconnectCache != nil {
		if err := disconnectCache(); err != nil {
			t.Fatal(err)
		}
		_, pushErr := conn.PushOutput(ctx, upstream.Chunk{TerminalID: id, Channel: upstream.ChannelStdout, Offset: 2, Data: []byte("cd")})
		if !errors.Is(pushErr, upstream.ErrRetry) {
			t.Fatalf("push with unavailable cache = %v, want retry", pushErr)
		}
		read(2, 2, "cd")
		if eventErr := conn.PushEvent(ctx, upstream.Event{ID: "evt_done", TerminalID: id, Result: upstream.Result{Kind: upstream.ResultExit, Output: &upstream.OutputEnd{Stdout: 4}}}); eventErr != nil {
			t.Fatalf("cache failure blocked the final event: %v", eventErr)
		}
		return
	}
	read(2, 2, "cd")
	push(2, "cd", false, 4)
	push(4, "ef", true, 6)
	read(1, 3, "bcd")
	srv.SetOffline(true)
	read(1, 10, "bcdef")
	if _, err := srv.API.ReadProcessOutput(srv.Manager(ctx), record, "stdout", 6, 1); err == nil {
		t.Fatal("cache end was reported as end of file while the daemon was offline")
	}
}

func TestOverflowEvidenceCannotDeclareLossOrConfirmAnEvent(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)
	ctx := t.Context()
	dialer := newDialer(srv, srv.Workspace)
	first, err := dialer.Dial(ctx, "first")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = first.Close() }()
	if err = first.SendHello(ctx, upstream.Hello{StartSeq: first.StartSeq(), Complete: true}); err != nil {
		t.Fatal(err)
	}
	awaitRoute(t, srv)
	srv.InterceptSpawn(func(func() error) error { return errInterrupted })
	makeUnconfirmed := func() string {
		in := srv.Attempt("once")
		id := in.TerminalID.String()
		_, startErr := srv.API.Launch(srv.Manager(ctx), in)
		if !errors.Is(startErr, errInterrupted) {
			t.Fatal(startErr)
		}
		return id
	}
	firstID, lastID, unreported := makeUnconfirmed(), makeUnconfirmed(), makeUnconfirmed()
	ids := make([]string, 1, 1026)
	ids[0] = firstID
	for range 1024 {
		ids = append(ids, srv.Attempt().TerminalID.String())
	}
	ids = append(ids, lastID)
	second, err := dialer.Dial(ctx, "replacement")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = second.Close() }()
	if err = second.SendHello(ctx, upstream.Hello{StartSeq: second.StartSeq(), Complete: true, Overflow: ids}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the last evidence page", func() bool { return srv.Record(t, lastID).UnresolvedReported })
	for _, id := range []string{firstID, lastID, unreported} {
		if got := srv.Record(t, id); got.UnresolvedReported != (id != unreported) || got.Result != nil || srv.Events.Len() != 0 {
			t.Fatalf("unexpected evidence: %+v", got)
		}
	}
	ev := upstream.Event{ID: "evt_last", TerminalID: lastID, Result: upstream.Result{Kind: upstream.ResultExit, ExitCode: 5, Output: &upstream.OutputEnd{}}}
	if err = second.PushEvent(ctx, ev); err != nil {
		t.Fatal(err)
	}
	if got := srv.Record(t, lastID); got.Result == nil || got.Result.ExitCode == nil || *got.Result.ExitCode != 5 || got.FinalEventID != ev.ID || srv.Events.Len() != 1 {
		t.Fatalf("final event: %+v", got)
	}
}
