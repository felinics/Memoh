//go:build linux || darwin

package connect_test

import (
	"errors"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"uuid"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/daemon"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/store"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream"
)

func TestAnswersToEventsAndOutputKeepTheConnection(t *testing.T) {
	t.Parallel()
	srv := newTestLinkServer(t)
	dialer := srv.NewDialer()
	conn, err := dialer.Dial(t.Context(), "instance")
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = conn.Close() }()
	identity, err := dialer.Identify(t.Context())
	if err != nil || identity != conn.Identity() || identity.WorkspaceID != srv.WorkspaceID {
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

	id := srv.Spawn(t, &linkv1.Command{Argv: []string{"true"}})
	unknown := "trm_" + uuid.NewV7().String()
	srv.mu.Lock()
	srv.knownTerminals[unknown] = "wrk_foreign"
	srv.mu.Unlock()

	event := func(terminalID, eventID string, result upstream.Result) upstream.Event {
		return upstream.Event{ID: eventID, TerminalID: terminalID, Result: result}
	}
	exit := upstream.Result{Kind: upstream.ResultExit, Output: &upstream.OutputEnd{}}

	requireRejected(t, conn.PushEvent(t.Context(), event(unknown, "evt_unknown", exit)), upstream.RejectUnavailable)
	_, err = conn.PushOutput(t.Context(), upstream.Chunk{TerminalID: unknown, Channel: upstream.ChannelStdout, Data: []byte("x")})
	requireRejected(t, err, upstream.RejectUnavailable)

	var retryEvent atomic.Bool
	retryEvent.Store(true)
	srv.mu.Lock()
	srv.onEvent = func(ev *linkv1.FinalEvent) *linkv1.ConnectResponse {
		if retryEvent.Load() {
			return &linkv1.ConnectResponse{Body: &linkv1.ConnectResponse_EventRetry{
				EventRetry: &linkv1.EventRetry{EventId: ev.GetEventId()},
			}}
		}
		return nil
	}
	srv.mu.Unlock()

	if err := conn.PushEvent(t.Context(), event(id, "evt_exit", exit)); !errors.Is(err, upstream.ErrRetry) {
		t.Fatalf("PushEvent while the server asks for retry = %v, want ErrRetry", err)
	}
	retryEvent.Store(false)
	for range 2 {
		if err := conn.PushEvent(t.Context(), event(id, "evt_exit", exit)); err != nil {
			t.Fatalf("PushEvent: %v", err)
		}
	}
	requireRejected(t, conn.PushEvent(t.Context(), event(id, "evt_other", exit)), upstream.RejectConflict)

	// A start failure may contain invalid UTF-8 bytes; connect sanitizes before sending.
	failed := srv.Spawn(t, &linkv1.Command{Argv: []string{"true"}})
	binary := upstream.Result{Kind: upstream.ResultStartFailed, StartFailure: &upstream.StartFailure{Reason: upstream.FailureOther, Message: "a\x00b\xffc"}}
	if err := conn.PushEvent(t.Context(), event(failed, "evt_binary", binary)); err != nil {
		t.Fatalf("PushEvent with bytes that are not text: %v", err)
	}

	var tempOutput atomic.Bool
	tempOutput.Store(true)
	srv.mu.Lock()
	srv.onOutput = func(ch *linkv1.OutputChunk) *linkv1.ConnectResponse {
		if tempOutput.Load() {
			return &linkv1.ConnectResponse{Body: &linkv1.ConnectResponse_OutputReject{
				OutputReject: &linkv1.OutputReject{RequestId: ch.GetRequestId(), Reason: linkv1.OutputRejectReason_OUTPUT_REJECT_REASON_TEMPORARY},
			}}
		}
		return nil
	}
	srv.mu.Unlock()
	if _, err := conn.PushOutput(t.Context(), upstream.Chunk{TerminalID: id, Channel: upstream.ChannelStdout, Data: []byte("x")}); !errors.Is(err, upstream.ErrRetry) {
		t.Fatalf("PushOutput with temporary rejection = %v, want ErrRetry", err)
	}
	tempOutput.Store(false)
	if ack, err := conn.PushOutput(t.Context(), upstream.Chunk{TerminalID: id, Channel: upstream.ChannelStdout, Data: []byte("x")}); err != nil || !ack.Accepted || ack.Length != 1 {
		t.Fatalf("PushOutput = (%+v, %v), want accepted length 1", ack, err)
	}
}

func TestStateDirectoryCannotMoveToAnotherWorkspaceButSurvivesRotation(t *testing.T) {
	t.Parallel()
	srv := newTestLinkServer(t)
	other := srv.NewWorkspace()
	dir := t.TempDir()
	stop := runDaemonUntil(t, srv.testWorkspace, dir)
	srv.WaitResult(t, srv.Spawn(t, &linkv1.Command{Argv: []string{"/bin/sh", "-c", "exit 0"}}))
	stop()

	st, err := store.Open(t.Context(), filepath.Join(dir, daemon.StateFile))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	moved := daemon.New(daemon.Config{Store: st, Dialer: other.NewDialer(), OutputDir: filepath.Join(dir, daemon.OutputDir), WorkspaceID: other.WorkspaceID})
	if err := moved.Run(t.Context()); !errors.Is(err, store.ErrIdentityMismatch) {
		t.Fatalf("Run with another Workspace = %v, want ErrIdentityMismatch", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	srv.Revoke(srv.testWorkspace)
	rotated := srv.IssueToken(srv.WorkspaceID)
	stop = runDaemonUntil(t, rotated, dir)
	defer stop()
	srv.WaitResult(t, srv.Spawn(t, &linkv1.Command{Argv: []string{"/bin/sh", "-c", "exit 0"}}))
}

func TestOverflowEvidencePaginatesOverWebSocket(t *testing.T) {
	t.Parallel()
	srv := newTestLinkServer(t)
	ctx := t.Context()
	dialer := srv.NewDialer()

	firstID := "trm_" + uuid.NewV7().String()
	lastID := "trm_" + uuid.NewV7().String()
	ids := make([]string, 1, 1026)
	ids[0] = firstID
	for range 1024 {
		ids = append(ids, "trm_"+uuid.NewV7().String())
	}
	ids = append(ids, lastID)

	conn, err := dialer.Dial(ctx, "replacement")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err = conn.SendHello(ctx, upstream.Hello{StartSeq: conn.StartSeq(), Complete: true, Overflow: ids}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "all overflow pages to arrive", func() bool {
		return len(srv.Unresolved()) == len(ids)
	})
	hello, ok := srv.LastHello(srv.WorkspaceID)
	if !ok || hello.GetComplete() {
		t.Fatalf("Hello with overflow must not claim Complete: %+v", hello)
	}
	got := srv.Unresolved()
	if !slices.Equal(got, ids) {
		t.Fatalf("unresolved count = %d, want %d", len(got), len(ids))
	}
	ev := upstream.Event{ID: "evt_last", TerminalID: lastID, Result: upstream.Result{Kind: upstream.ResultExit, ExitCode: 5, Output: &upstream.OutputEnd{}}}
	if err = conn.PushEvent(ctx, ev); err != nil {
		t.Fatal(err)
	}
	stored, ok := srv.FinalEvent(lastID)
	if !ok || stored.GetExitCode() != 5 || stored.GetEventId() != ev.ID {
		t.Fatalf("final event = %+v", stored)
	}
}

func requireRejected(t *testing.T, err error, want upstream.RejectReason) {
	t.Helper()
	if rejected, ok := errors.AsType[*upstream.RejectedError](err); !ok || rejected.Reason != want {
		t.Fatalf("error = %v, want rejected with %s", err, want)
	}
}
