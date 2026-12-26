//go:build linux || darwin

package connect_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
	"uuid"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/daemon"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/store"
)

func TestEchoCommandRunsEndToEndOverWebSocket(t *testing.T) {
	t.Parallel()
	srv := newTestLinkServer(t)
	dialer := srv.NewDialer()

	stateDir := t.TempDir()
	st, err := store.Open(t.Context(), filepath.Join(stateDir, daemon.StateFile))
	if err != nil {
		t.Fatalf("open daemon store: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close daemon store: %v", closeErr)
		}
	})
	runCtx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	d := daemon.New(daemon.Config{
		Store: st, Dialer: dialer, OutputDir: filepath.Join(stateDir, daemon.OutputDir), WorkspaceID: srv.WorkspaceID,
		RedialDelay: 20 * time.Millisecond, OutputPollInterval: 20 * time.Millisecond,
	})
	go func() { done <- d.Run(runCtx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case runErr := <-done:
			if runErr != nil && !errors.Is(runErr, context.Canceled) {
				t.Errorf("daemon Run: %v", runErr)
			}
		case <-time.After(10 * time.Second):
			t.Error("daemon did not stop")
		}
	})

	srv.AwaitRoute(t, srv.WorkspaceID)
	terminalID := "trm_" + uuid.NewV7().String()
	reply, err := srv.CallCommand(t.Context(), srv.WorkspaceID, &linkv1.Command{
		Kind:       linkv1.CommandKind_COMMAND_KIND_SPAWN,
		TerminalId: terminalID,
		Argv:       []string{"/bin/sh", "-c", "printf hi"},
	})
	if err != nil || reply.GetStatus() != linkv1.ReplyStatus_REPLY_STATUS_OK {
		t.Fatalf("spawn reply = (%+v, %v), want OK", reply, err)
	}

	ev := srv.WaitResult(t, terminalID)
	if ev.GetResult() != linkv1.ResultKind_RESULT_KIND_EXIT || ev.ExitCode == nil || ev.GetExitCode() != 0 {
		t.Fatalf("terminal result = %+v, want exit 0", ev)
	}
	if ev.StdoutOffset == nil || ev.GetStdoutOffset() != 2 || ev.StderrOffset == nil || ev.GetStderrOffset() != 0 {
		t.Fatalf("final output offsets = stdout %v stderr %v, want 2 and 0", ev.StdoutOffset, ev.StderrOffset)
	}

	eventually(t, "output pushed over WebSocket", func() bool {
		return string(srv.Output(terminalID, linkv1.Channel_CHANNEL_STDOUT)) == "hi"
	})

	readReply, err := srv.CallCommand(t.Context(), srv.WorkspaceID, &linkv1.Command{
		Kind:       linkv1.CommandKind_COMMAND_KIND_READ_OUTPUT,
		TerminalId: terminalID,
		Channel:    linkv1.Channel_CHANNEL_STDOUT,
		Offset:     0,
		Limit:      1024,
	})
	if err != nil || readReply.GetStatus() != linkv1.ReplyStatus_REPLY_STATUS_OK || string(readReply.GetOutput()) != "hi" {
		t.Fatalf("read output reply = (%+v, %v), want hi", readReply, err)
	}
}
