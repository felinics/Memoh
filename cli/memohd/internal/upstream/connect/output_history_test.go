//go:build linux || darwin

package connect_test

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/cli/memohd/internal/proc/proctest"
	"github.com/felinics/memoh/v2/server/domains/workspace/linktest"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
)

func historyWorkspace(t *testing.T) (context.Context, public.Workspace) {
	t.Helper()
	srv := linktest.New(t)
	stop := runDaemonUntil(t, srv, t.TempDir())
	t.Cleanup(stop)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(cancel)
	ctx = authctx.WithContext(ctx, authctxtest.Customer(uuid.NewV7(), srv.TenantID, public.PermRead, public.PermExecute, public.PermTeam))
	if !proctest.Eventually(10*time.Second, func() bool {
		_, err := srv.Daemon.CurrentBoot(ctx, srv.TenantID, srv.WorkspaceID)
		return err == nil
	}) {
		t.Fatal("daemon did not connect")
	}
	ws, err := srv.API.Open(ctx, srv.WorkspaceID)
	if err != nil {
		t.Fatal(err)
	}
	return ctx, ws
}

func TestOfflineAttachmentResumesTheSamePipeAfterReconnect(t *testing.T) {
	srv := linktest.New(t)
	dialer := &dropReply{Dialer: newDialer(srv, srv.Workspace), server: srv}
	stop := runWithDialer(t, srv.Workspace, t.TempDir(), dialer)
	defer stop()
	awaitRoute(t, srv)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	ctx = authctx.WithContext(ctx, authctxtest.Customer(uuid.NewV7(), srv.TenantID, public.PermRead, public.PermExecute, public.PermTeam))
	before, err := srv.Daemon.CurrentBoot(ctx, srv.TenantID, srv.WorkspaceID)
	if err != nil {
		t.Fatal(err)
	}
	ws, err := srv.API.Open(ctx, srv.WorkspaceID)
	if err != nil {
		t.Fatal(err)
	}
	p, err := ws.Command("/bin/sh", "-c", "printf ready; cat; exit 7").Spawn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var prefix strings.Builder
	for out, readErr := range p.Output(ctx) {
		if readErr != nil || out.Stream != public.StreamStdout {
			t.Fatalf("initial output: %v, %v", out, readErr)
		}
		prefix.Write(out.Data)
		if prefix.Len() >= len("ready") {
			break
		}
	}
	ref, from := p.Ref(), p.Offsets()
	if prefix.String() != "ready" || from[public.StreamStdout] != 5 {
		t.Fatalf("prefix %q at %v", prefix.String(), from)
	}
	srv.SetOffline(true)
	eventually(t, "the old route to close", func() bool {
		_, routeErr := srv.Daemon.CurrentBoot(ctx, srv.TenantID, srv.WorkspaceID)
		return routeErr != nil
	})
	short, end := context.WithTimeout(ctx, 100*time.Millisecond)
	_, err = p.Wait(short)
	end()
	p.Detach()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("offline wait: %v", err)
	}
	reopened, err := srv.API.Open(ctx, srv.WorkspaceID)
	if err != nil {
		t.Fatal(err)
	}
	next, err := reopened.Attach(ctx, ref, from)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Detach()
	srv.SetOffline(false)
	awaitRoute(t, srv)
	after, err := srv.Daemon.CurrentBoot(ctx, srv.TenantID, srv.WorkspaceID)
	if err != nil || after.Sequence != before.Sequence || after.Epoch <= before.Epoch {
		t.Fatalf("expected a new connection on the original run: %v", err)
	}
	if err = next.SendInput(ctx, []byte("continued")); err != nil {
		t.Fatal(err)
	}
	if err = next.CloseStdin(ctx); err != nil {
		t.Fatal(err)
	}
	var tail strings.Builder
	for out, readErr := range next.Output(ctx) {
		if readErr != nil || out.Stream != public.StreamStdout {
			t.Fatalf("resumed output: %v, %v", out, readErr)
		}
		tail.Write(out.Data)
	}
	state, err := next.Wait(ctx)
	if err != nil || state == nil || state.ExitCode != 7 || next.Ref() != ref || tail.String() != "continued" || dialer.spawns.Load() != 1 {
		t.Fatalf("after reconnect: output=%q state=%v spawns=%d err=%v", tail.String(), state, dialer.spawns.Load(), err)
	}
}

func TestReadSavedOutputAfterWaitWithoutAdvancingLiveCursors(t *testing.T) {
	t.Parallel()
	ctx, ws := historyWorkspace(t)
	p, err := ws.Command("/bin/sh", "-c", "printf abcdef; printf XYZ >&2; exit 17").Spawn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Detach()
	state, err := p.Wait(ctx)
	if err != nil || state == nil || state.ExitCode != 17 {
		t.Fatalf("exit = %+v, %v", state, err)
	}
	r, ok := p.(public.OutputReader)
	if !ok {
		t.Fatal("no output history on a pipe process")
	}
	before := p.Offsets()
	for _, tc := range []struct {
		stream        public.Stream
		offset, limit int64
		want          string
		eof           bool
	}{
		{public.StreamStdout, 2, 2, "cd", false},
		{public.StreamStderr, 1, 10, "YZ", true},
		{public.StreamStdout, 0, 6, "abcdef", true},
		{public.StreamStdout, 6, 1, "", true},
		{public.StreamStderr, 0, 1, "X", false},
	} {
		chunk, readErr := r.ReadOutput(ctx, tc.stream, tc.offset, tc.limit)
		if readErr != nil || chunk.Stream != tc.stream || chunk.Offset != tc.offset || string(chunk.Data) != tc.want || chunk.EOF != tc.eof || chunk.Lost != 0 {
			t.Fatalf("read %+v = %+v, %v", tc, chunk, readErr)
		}
	}
	if chunk, err := r.ReadOutput(ctx, public.StreamStdout, 7, 1); !errors.Is(err, fs.ErrInvalid) || chunk.EOF {
		t.Fatalf("past end: %+v, %v", chunk, err)
	}
	if !maps.Equal(before, p.Offsets()) {
		t.Fatal("reading history advanced the live cursor")
	}
	got := map[public.Stream]string{}
	for chunk, readErr := range p.Output(ctx) {
		if readErr != nil {
			t.Fatal(readErr)
		}
		got[chunk.Stream] += string(chunk.Data)
	}
	if got[public.StreamStdout] != "abcdef" || got[public.StreamStderr] != "XYZ" {
		t.Fatalf("live output = %v", got)
	}
	if chunk, err := r.ReadOutput(ctx, public.StreamStdout, 0, 1); err != nil || string(chunk.Data) != "a" {
		t.Fatalf("read after drain: %+v, %v", chunk, err)
	}
}

func TestSavedOutputReadsDaemonFilesBeyondTheCachedPrefix(t *testing.T) {
	t.Parallel()
	ctx, ws := historyWorkspace(t)
	p, err := ws.Command("/bin/sh", "-c", "dd if=/dev/zero bs=65536 count=17 2>/dev/null && printf 'tail'").Spawn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Detach()
	state, err := p.Wait(ctx)
	if err != nil || !state.Success() {
		t.Fatalf("exit = %+v, %v", state, err)
	}
	r, ok := p.(public.OutputReader)
	if !ok {
		t.Fatal("missing output history")
	}
	const tailAt = 17 * 65536
	for range 2 {
		got, readErr := r.ReadOutput(ctx, public.StreamStdout, tailAt, 16)
		if readErr != nil || !got.EOF || got.Offset != tailAt || string(got.Data) != "tail" {
			t.Fatalf("tail = %+v, %v", got, readErr)
		}
	}
	if p.Offsets()[public.StreamStdout] != 0 {
		t.Fatal("a random file read consumed the live stream")
	}
}
