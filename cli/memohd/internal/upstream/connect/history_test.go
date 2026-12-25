//go:build linux || darwin

package connect_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/domains/workspace/linktest"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

func TestHistorySeparatesMissingFilesOfflineAndEOF(t *testing.T) {
	srv := linktest.New(t)
	dir := t.TempDir()
	stop := runDaemonUntilStopped(t, srv, srv.Workspace, dir)
	t.Cleanup(stop)
	// Request the tail beyond the output cache's prefix, even while online.
	const tail = 1 << 20
	id := createEventually(t, srv, "sh", "-c", "head -c 1048576 /dev/zero; printf x; exit 17")
	waitResult(t, srv, id)
	ws, ctx, _ := openProject(t, srv)
	row, lookupErr := srv.API.LookupProcess(ctx, srv.WorkspaceID, srv.Record(t, id).Ref)
	if lookupErr != nil || row.Result.StdoutOffset == nil || *row.Result.StdoutOffset != tail+1 {
		t.Fatalf("end offset: %+v %v", row.Result, lookupErr)
	}
	p, bindErr := ws.Attach(ctx, row.Ref, nil)
	if bindErr != nil {
		t.Fatal(bindErr)
	}
	defer p.Detach()
	reader := requireProcessCapability[public.OutputReader](t, p)
	read := func() (public.Output, error) { return reader.ReadOutput(ctx, public.StreamStdout, tail, 1) }
	if out, err := read(); err != nil || !out.EOF || string(out.Data) != "x" {
		t.Fatalf("complete: %+v %v", out, err)
	}
	if err := os.Remove(filepath.Join(dir, "output", id, "stdout")); err != nil {
		t.Fatal(err)
	}
	if out, err := read(); !errors.Is(err, public.ErrOutputLost) || out.EOF || len(out.Data) > 0 {
		t.Fatalf("missing file: %+v %v", out, err)
	}
	if out, err := reader.ReadOutput(ctx, public.StreamStdout, tail+1, 1); err != nil || !out.EOF || len(out.Data) > 0 {
		t.Fatalf("end: %+v %v", out, err)
	}
	if _, err := srv.API.ReadProcessOutput(ctx, row, public.StreamStdout, tail, 1); !errors.Is(err, public.ErrOutputLost) {
		t.Fatalf("missing history: %v", err)
	}
	srv.SetOffline(true)
	srv.Restart(t)
	if out, err := read(); !errors.Is(err, public.ErrWorkspaceOffline) || out.EOF {
		t.Fatalf("offline: %+v %v", out, err)
	}
	if state, err := p.Wait(ctx); err != nil || state.ExitCode != 17 || p.Offsets()[public.StreamStdout] != 0 {
		t.Fatalf("result: %+v %v", state, err)
	}
}

func TestResultLookupSurvivesServerRestartWithoutAnOutputConsumer(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)
	runDaemon(t, srv, t.TempDir())
	awaitRoute(t, srv)
	ws, ctx, _ := openProject(t, srv)
	marker := filepath.Join(t.TempDir(), "runs")
	p, err := ws.Command("sh", "-c", `echo once >> "$1"; printf output; exit 23`, "sh", marker).Spawn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ref := p.Ref()
	p.Detach()
	eventually(t, "the exit notification", func() bool { return srv.Events.Len() == 1 })
	srv.Restart(t)
	reopened, err := srv.API.Open(ctx, srv.WorkspaceID)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		state, lookupErr := requireProcessCapability[public.ProcessResultReader](t, reopened).ProcessResult(ctx, ref)
		if lookupErr != nil || state == nil || state.ExitCode != 23 {
			t.Fatal(state, lookupErr)
		}
	}
	if data, readErr := os.ReadFile(marker); readErr != nil || string(data) != "once\n" {
		t.Fatalf("execution count %q %v", data, readErr)
	}
}

// Only the target knows whether a disconnected process has exited. Let the
// command write a marker after the revocation transaction has committed.
func TestOfflineRevocationCannotProveProcessExit(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)
	runDaemon(t, srv, t.TempDir())
	awaitRoute(t, srv)
	ws, ctx, _ := openProject(t, srv)
	dir := t.TempDir()
	cmd := ws.Command("sh", "-c", `cd "$1" || exit 2; touch ready; while [ ! -e release ]; do sleep 0.05; done; echo alive > after`, "sh", dir)
	cmd.Timeout = 10 * time.Second
	p, err := cmd.Spawn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Detach()
	eventually(t, "ready", func() bool { _, e := os.Stat(filepath.Join(dir, "ready")); return e == nil })
	srv.SetOffline(true)
	eventually(t, "disconnection", func() bool { _, e := srv.Daemon.CurrentBoot(ctx, srv.TenantID, srv.WorkspaceID); return e != nil })
	srv.RevokeElsewhere(t)
	wait, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if state, e := p.Wait(wait); state != nil || !errors.Is(e, public.ErrAccessRevoked) || !errors.Is(e, public.ErrOutcomeUnknown) {
		t.Fatalf("wait invented a result: %+v %v", state, e)
	}
	if state, e := requireProcessCapability[public.ProcessResultReader](t, ws).ProcessResult(ctx, p.Ref()); state != nil || !errors.Is(e, public.ErrAccessRevoked) {
		t.Fatal(state, e)
	}
	if _, e := ws.Attach(ctx, p.Ref(), nil); !errors.Is(e, public.ErrAccessRevoked) {
		t.Fatalf("attach after revocation: %v", e)
	}
	if _, e := requireProcessCapability[public.OutputReader](t, p).ReadOutput(ctx, public.StreamStdout, 0, 1); !errors.Is(e, public.ErrAccessRevoked) {
		t.Fatalf("history after revocation: %v", e)
	}
	if err = os.WriteFile(filepath.Join(dir, "release"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	eventually(t, "side effect after revocation", func() bool {
		data, e := os.ReadFile(filepath.Join(dir, "after"))
		return e == nil && string(data) == "alive\n"
	})
	if srv.Events.Len() != 1 || srv.Events.Events[0].Type != public.EventAccessRevokedV1 {
		t.Fatalf("unexpected process event: %v", srv.Events.Events)
	}
	if state, e := requireProcessCapability[public.ProcessResultReader](t, ws).ProcessResult(ctx, p.Ref()); state != nil || !errors.Is(e, public.ErrAccessRevoked) {
		t.Fatal(state, e)
	}
}

func requireProcessCapability[T any](t *testing.T, handle any) T {
	t.Helper()
	capability, ok := handle.(T)
	if !ok {
		t.Fatalf("%T does not offer %T", handle, (*T)(nil))
	}
	return capability
}
