//go:build linux || darwin

package connect_test

import (
	"os"
	"path/filepath"
	"testing"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/daemon"
)

func TestHistorySeparatesMissingFilesAndEOFOverWebSocket(t *testing.T) {
	t.Parallel()
	srv := newTestLinkServer(t)
	dir := t.TempDir()
	stop := runDaemonUntil(t, srv.testWorkspace, dir)
	defer stop()

	const tail = 1 << 20
	id := srv.Spawn(t, &linkv1.Command{
		Argv: []string{"sh", "-c", "head -c 1048576 /dev/zero; printf x; exit 17"},
	})
	ev := srv.WaitResult(t, id)
	if ev.GetResult() != linkv1.ResultKind_RESULT_KIND_EXIT || ev.GetExitCode() != 17 || ev.GetStdoutOffset() != tail+1 {
		t.Fatalf("result = %+v, want exit 17 and stdout offset %d", ev, tail+1)
	}

	read := func(offset int64) (*linkv1.CommandReply, error) {
		return srv.CallCommand(t.Context(), srv.WorkspaceID, &linkv1.Command{
			Kind:       linkv1.CommandKind_COMMAND_KIND_READ_OUTPUT,
			TerminalId: id,
			Channel:    linkv1.Channel_CHANNEL_STDOUT,
			Offset:     offset,
			Limit:      1,
		})
	}
	if reply, err := read(tail); err != nil || reply.GetStatus() != linkv1.ReplyStatus_REPLY_STATUS_OK || string(reply.GetOutput()) != "x" {
		t.Fatalf("complete tail = (%v, %v), want x", reply, err)
	}
	if err := os.Remove(filepath.Join(dir, daemon.OutputDir, id, "stdout")); err != nil {
		t.Fatal(err)
	}
	if reply, err := read(tail); err != nil || reply.GetStatus() != linkv1.ReplyStatus_REPLY_STATUS_NOT_FOUND || len(reply.GetOutput()) != 0 {
		t.Fatalf("missing output file = (%v, %v), want NOT_FOUND", reply, err)
	}
}

func TestResultDeliverySurvivesPeerDisconnect(t *testing.T) {
	t.Parallel()
	srv := newTestLinkServer(t)
	stop := runDaemonUntil(t, srv.testWorkspace, t.TempDir())
	defer stop()
	srv.AwaitRoute(t, srv.WorkspaceID)

	marker := filepath.Join(t.TempDir(), "runs")
	release := filepath.Join(t.TempDir(), "release")
	id := srv.Spawn(t, &linkv1.Command{
		Argv: []string{"sh", "-c", `echo once >> "$1"; while [ ! -e "$2" ]; do sleep 0.05; done; printf output; exit 23`, "sh", marker, release},
	})
	eventually(t, "marker written", func() bool {
		data, err := os.ReadFile(marker)
		return err == nil && string(data) == "once\n"
	})

	srv.SetOffline(true)
	eventually(t, "disconnection", func() bool {
		_, _, ok := srv.CurrentBoot(srv.WorkspaceID)
		return !ok
	})
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	srv.SetOffline(false)
	srv.AwaitRoute(t, srv.WorkspaceID)

	ev := srv.WaitResult(t, id)
	if ev.GetResult() != linkv1.ResultKind_RESULT_KIND_EXIT || ev.GetExitCode() != 23 {
		t.Fatalf("resumed exit = %+v, want exit 23", ev)
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != "once\n" {
		t.Fatalf("execution count = %q, %v", data, err)
	}
}
