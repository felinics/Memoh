//go:build linux || darwin

package connect_test

import (
	"context"
	"strings"
	"testing"
	"time"
	"uuid"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
)

func TestOfflinePipeResumesAfterReconnectOverWebSocket(t *testing.T) {
	t.Parallel()
	srv := newTestLinkServer(t)
	dialer := &dropReply{Dialer: srv.NewDialer(), server: srv}
	stop := runWithDialer(t, srv.testWorkspace, t.TempDir(), dialer)
	defer stop()
	srv.AwaitRoute(t, srv.WorkspaceID)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	beforeBoot, beforeEpoch, ok := srv.CurrentBoot(srv.WorkspaceID)
	if !ok {
		t.Fatal("missing initial route")
	}

	id := srv.Spawn(t, &linkv1.Command{
		Argv:  []string{"/bin/sh", "-c", "printf ready; cat; exit 7"},
		Stdin: true,
	})
	eventually(t, "initial prefix ready", func() bool {
		return string(srv.Output(id, linkv1.Channel_CHANNEL_STDOUT)) == "ready"
	})

	srv.SetOffline(true)
	eventually(t, "the old route to close", func() bool {
		_, _, online := srv.CurrentBoot(srv.WorkspaceID)
		return !online
	})
	srv.SetOffline(false)
	srv.AwaitRoute(t, srv.WorkspaceID)

	afterBoot, afterEpoch, ok := srv.CurrentBoot(srv.WorkspaceID)
	if !ok || afterBoot != beforeBoot || afterEpoch <= beforeEpoch {
		t.Fatalf("expected reconnect on same boot: before=(%d,%d) after=(%d,%d)", beforeBoot, beforeEpoch, afterBoot, afterEpoch)
	}

	reply, err := srv.CallCommand(ctx, srv.WorkspaceID, &linkv1.Command{
		Kind:       linkv1.CommandKind_COMMAND_KIND_WRITE_STDIN,
		TerminalId: id,
		WriteId:    uuid.NewV7().String(),
		Data:       []byte("continued"),
	})
	if err != nil || reply.GetStatus() != linkv1.ReplyStatus_REPLY_STATUS_OK {
		t.Fatalf("write after reconnect = (%v, %v)", reply, err)
	}
	reply, err = srv.CallCommand(ctx, srv.WorkspaceID, &linkv1.Command{
		Kind:       linkv1.CommandKind_COMMAND_KIND_CLOSE_STDIN,
		TerminalId: id,
	})
	if err != nil || reply.GetStatus() != linkv1.ReplyStatus_REPLY_STATUS_OK {
		t.Fatalf("close stdin after reconnect = (%v, %v)", reply, err)
	}

	ev := srv.WaitResult(t, id)
	if ev.GetResult() != linkv1.ResultKind_RESULT_KIND_EXIT || ev.GetExitCode() != 7 {
		t.Fatalf("exit = %+v, want 7", ev)
	}

	var tail strings.Builder
	offset := int64(5)
	for {
		out, readErr := srv.CallCommand(ctx, srv.WorkspaceID, &linkv1.Command{
			Kind:       linkv1.CommandKind_COMMAND_KIND_READ_OUTPUT,
			TerminalId: id,
			Channel:    linkv1.Channel_CHANNEL_STDOUT,
			Offset:     offset,
			Limit:      64,
		})
		if readErr != nil || out.GetStatus() != linkv1.ReplyStatus_REPLY_STATUS_OK {
			t.Fatalf("read tail = (%v, %v)", out, readErr)
		}
		if len(out.GetOutput()) == 0 {
			break
		}
		tail.Write(out.GetOutput())
		offset += int64(len(out.GetOutput()))
	}
	if tail.String() != "continued" || dialer.spawns.Load() != 1 {
		t.Fatalf("tail=%q spawns=%d", tail.String(), dialer.spawns.Load())
	}
}

func TestReadSavedOutputAfterExitOverWebSocket(t *testing.T) {
	t.Parallel()
	srv := newTestLinkServer(t)
	stop := runDaemonUntil(t, srv.testWorkspace, t.TempDir())
	defer stop()

	id := srv.Spawn(t, &linkv1.Command{
		Argv: []string{"/bin/sh", "-c", "printf abcdef; printf XYZ >&2; exit 17"},
	})
	ev := srv.WaitResult(t, id)
	if ev.GetResult() != linkv1.ResultKind_RESULT_KIND_EXIT || ev.GetExitCode() != 17 {
		t.Fatalf("exit = %+v", ev)
	}

	for _, tc := range []struct {
		channel       linkv1.Channel
		offset, limit int64
		want          string
	}{
		{linkv1.Channel_CHANNEL_STDOUT, 2, 2, "cd"},
		{linkv1.Channel_CHANNEL_STDERR, 1, 10, "YZ"},
		{linkv1.Channel_CHANNEL_STDOUT, 0, 6, "abcdef"},
		{linkv1.Channel_CHANNEL_STDOUT, 6, 1, ""},
		{linkv1.Channel_CHANNEL_STDERR, 0, 1, "X"},
	} {
		reply, err := srv.CallCommand(t.Context(), srv.WorkspaceID, &linkv1.Command{
			Kind:       linkv1.CommandKind_COMMAND_KIND_READ_OUTPUT,
			TerminalId: id,
			Channel:    tc.channel,
			Offset:     tc.offset,
			Limit:      int32(tc.limit),
		})
		if err != nil || reply.GetStatus() != linkv1.ReplyStatus_REPLY_STATUS_OK || string(reply.GetOutput()) != tc.want {
			t.Fatalf("read %+v = (%v, %v), want %q", tc, reply, err, tc.want)
		}
	}
}

func TestSavedOutputReadsDaemonFilesBeyondOneMiB(t *testing.T) {
	t.Parallel()
	srv := newTestLinkServer(t)
	stop := runDaemonUntil(t, srv.testWorkspace, t.TempDir())
	defer stop()

	id := srv.Spawn(t, &linkv1.Command{
		Argv: []string{"/bin/sh", "-c", "dd if=/dev/zero bs=65536 count=17 2>/dev/null && printf 'tail'"},
	})
	ev := srv.WaitResult(t, id)
	if ev.GetResult() != linkv1.ResultKind_RESULT_KIND_EXIT || ev.GetExitCode() != 0 {
		t.Fatalf("exit = %+v", ev)
	}

	const tailAt = 17 * 65536
	for range 2 {
		reply, err := srv.CallCommand(t.Context(), srv.WorkspaceID, &linkv1.Command{
			Kind:       linkv1.CommandKind_COMMAND_KIND_READ_OUTPUT,
			TerminalId: id,
			Channel:    linkv1.Channel_CHANNEL_STDOUT,
			Offset:     tailAt,
			Limit:      16,
		})
		if err != nil || reply.GetStatus() != linkv1.ReplyStatus_REPLY_STATUS_OK || string(reply.GetOutput()) != "tail" {
			t.Fatalf("tail = (%v, %v), want tail", reply, err)
		}
	}
}
