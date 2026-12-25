package integration_test

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"math"
	"strings"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/flags"
)

type deliveryGate struct {
	flags.Evaluator
	allowed int
}

func (g *deliveryGate) IsReleaseEnabled(context.Context, string, uuid.UUID, bool) bool {
	g.allowed--
	return g.allowed >= 0
}

func savedOutput(t *testing.T, p public.Process) public.OutputReader {
	t.Helper()
	r, ok := p.(public.OutputReader)
	if !ok {
		t.Fatal("missing pipe history capability")
	}
	return r
}

func TestOutputHistoryChecksEveryCallerAndRejectsExpiredBindings(t *testing.T) {
	t.Parallel()
	f := newWorkspaceCase(t)
	actor := uuid.NewV7()
	caller := func(principal, tenant uuid.UUID, permissions ...authctx.Permission) context.Context {
		return authctx.WithContext(t.Context(), authctxtest.Customer(principal, tenant, permissions...))
	}
	owner := caller(actor, f.tenantID, public.PermRead, public.PermExecute, public.PermTeam)
	reader := caller(actor, f.tenantID, public.PermRead, public.PermTeam)
	ws, err := f.svc.Open(owner, f.ID)
	if err != nil {
		t.Fatal(err)
	}
	process, err := ws.Command("true").Spawn(owner)
	if err != nil {
		t.Fatal(err)
	}
	defer process.Detach()
	ref := process.Ref()
	resumed, err := ws.Attach(owner, ref, public.Offsets{public.StreamStdout: 4})
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Detach()
	r := savedOutput(t, resumed)
	f.daemon.output = domain.OutputChunk{Data: []byte("x"), NextOffset: 1}
	for _, bad := range []context.Context{t.Context(), reader, caller(actor, f.tenantID), caller(actor, uuid.NewV7(), public.PermRead, public.PermExecute, public.PermTeam), caller(uuid.NewV7(), f.tenantID, public.PermRead, public.PermExecute, public.PermTeam)} {
		if chunk, readErr := r.ReadOutput(bad, public.StreamStdout, 0, 1); readErr == nil || chunk.EOF || len(chunk.Data) != 0 {
			t.Fatalf("unauthorized read: %+v %v", chunk, readErr)
		}
	}
	if len(f.daemon.reads) != 0 {
		t.Fatal("denied read reached the daemon")
	}
	if got, readErr := r.ReadOutput(owner, public.StreamStdout, 0, 1); readErr != nil || string(got.Data) != "x" || got.EOF || resumed.Offsets()[public.StreamStdout] != 4 {
		t.Fatalf("independent read: %+v, %v", got, readErr)
	}
	id := f.daemon.spawns[0].TerminalID
	conn := f.db.OpenSuperuser(t)
	for _, query := range []string{`UPDATE public.ws_terminals SET created_at = created_at + interval '1 second' WHERE id=$1`, `DELETE FROM public.ws_terminals WHERE id=$1`} {
		if _, err = conn.Exec(owner, query, id.UUID()); err != nil {
			t.Fatal(err)
		}
		if chunk, readErr := r.ReadOutput(owner, public.StreamStdout, 0, 1); !errors.Is(readErr, public.ErrProcessNotFound) || chunk.EOF || len(chunk.Data) != 0 {
			t.Fatalf("stale reference: %+v, %v", chunk, readErr)
		}
	}
	if len(f.daemon.reads) != 1 {
		t.Fatal("stale handle fetched output")
	}
}

func TestSavedOutputReportsOnlyConfirmedEnds(t *testing.T) {
	for name, tc := range map[string]struct {
		result  *domain.TerminalResult
		readErr error
		want    error
		eof     bool
	}{
		"still running":           {},
		"offline":                 {readErr: process.ErrNotConnected, want: public.ErrWorkspaceOffline},
		"unknown outcome":         {result: &domain.TerminalResult{Result: domain.ResultLost}, want: public.ErrOutcomeUnknown},
		"failed launch":           {result: &domain.TerminalResult{Result: domain.ResultStartFailed, FailureReason: "missing executable"}, want: public.ErrStartFailed},
		"missing final offsets":   {result: &domain.TerminalResult{Result: domain.ResultDied}, want: public.ErrOutputLost},
		"missing bytes":           {result: &domain.TerminalResult{Result: domain.ResultExit, ExitCode: new(int32(17)), StdoutOffset: new(int64(3)), StderrOffset: new(int64)}, want: public.ErrOutputLost},
		"incomplete output":       {result: &domain.TerminalResult{Result: domain.ResultExit, ExitCode: new(int32), StdoutOffset: new(int64), StderrOffset: new(int64), OutputMayBeIncomplete: true}, want: public.ErrOutputLost},
		"empty confirmed channel": {result: &domain.TerminalResult{Result: domain.ResultExit, ExitCode: new(int32), StdoutOffset: new(int64), StderrOffset: new(int64)}, readErr: process.ErrNotConnected, eof: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newProcessCase(t, false)
			f.link.data = nil
			f.link.readErr = tc.readErr
			p := f.bind(t, nil)
			defer p.Detach()
			if tc.result != nil {
				f.complete(t, *tc.result)
			}
			got, err := savedOutput(t, p).ReadOutput(t.Context(), public.StreamStdout, 0, 8)
			if !errors.Is(err, tc.want) || got.EOF != tc.eof || len(got.Data) != 0 {
				t.Fatalf("read: %+v, %v", got, err)
			}
			if tc.result != nil && tc.result.ExitCode != nil {
				state, waitErr := p.Wait(t.Context())
				if waitErr != nil || state == nil || state.ExitCode != int(*tc.result.ExitCode) {
					t.Fatalf("output error obscured known exit: %+v, %v", state, waitErr)
				}
			}
		})
	}
}

func TestSavedOutputDoesNotConsumeTheLiveIterator(t *testing.T) {
	t.Parallel()
	f := newProcessCase(t, false)
	p := f.bind(t, nil)
	r := savedOutput(t, p)
	f.complete(t, domain.TerminalResult{Result: domain.ResultExit, ExitCode: new(int32), StdoutOffset: new(int64(4)), StderrOffset: new(int64(3))})
	var live strings.Builder
	for chunk, err := range p.Output(t.Context()) {
		if err != nil {
			t.Fatal(err)
		}
		if chunk.Stream == public.StreamStdout {
			live.Write(chunk.Data)
		}
		before := p.Offsets()
		got, readErr := r.ReadOutput(t.Context(), public.StreamStdout, 2, 2)
		if readErr != nil || string(got.Data) != "cd" || !got.EOF || !maps.Equal(before, p.Offsets()) {
			t.Fatalf("history during output: %+v %v", got, readErr)
		}
	}
	if live.String() != "abcd" {
		t.Fatalf("live output = %q", live.String())
	}
	for _, bounds := range [][2]int64{{-1, 1}, {0, 0}, {0, -1}, {5, 1}, {math.MaxInt64, 1}} {
		if got, err := r.ReadOutput(t.Context(), public.StreamStdout, bounds[0], bounds[1]); !errors.Is(err, fs.ErrInvalid) || got.EOF {
			t.Fatalf("invalid range %v: %+v, %v", bounds, got, err)
		}
	}
	if _, err := r.ReadOutput(t.Context(), public.StreamTerminal, 0, 1); !errors.Is(err, public.ErrUnsupported) {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got, err := r.ReadOutput(ctx, public.StreamStdout, 4, 1); !errors.Is(err, context.Canceled) || got.EOF {
		t.Fatalf("canceled: %+v %v", got, err)
	}
	p.Detach()
	if got, err := r.ReadOutput(t.Context(), public.StreamStdout, 4, 1); !errors.Is(err, public.ErrDetached) || got.EOF {
		t.Fatalf("detached: %+v %v", got, err)
	}
}

func TestPTYHasNoSavedPipeHistory(t *testing.T) {
	t.Parallel()
	f := newProcessCase(t, true)
	p := f.bind(t, nil)
	defer p.Detach()
	for _, stream := range []public.Stream{public.StreamStdout, public.StreamStderr, public.StreamTerminal} {
		chunk, err := savedOutput(t, p).ReadOutput(t.Context(), stream, 0, 8)
		if !errors.Is(err, public.ErrUnsupported) || chunk.EOF || len(chunk.Data) != 0 {
			t.Fatalf("%q: %+v %v", stream, chunk, err)
		}
	}
}

func TestSavedOutputReturnsTruncatedTailWithoutClaimingEOF(t *testing.T) {
	t.Parallel()
	f := newProcessCase(t, false)
	p := f.bind(t, nil)
	defer p.Detach()
	f.complete(t, domain.TerminalResult{Result: domain.ResultExit, ExitCode: new(int32(17)), StdoutOffset: new(int64(4)), StderrOffset: new(int64(3)), OutputMayBeIncomplete: true})
	r := savedOutput(t, p)
	chunk, err := r.ReadOutput(t.Context(), public.StreamStdout, 2, 2)
	if !errors.Is(err, public.ErrOutputLost) || chunk.EOF || string(chunk.Data) != "cd" {
		t.Fatalf("truncated tail: %+v %v", chunk, err)
	}
	state, waitErr := p.Wait(t.Context())
	if waitErr != nil || state.ExitCode != 17 || !state.OutputIncomplete {
		t.Fatalf("exit: %+v %v", state, waitErr)
	}
}

func TestDeliveryFailurePreservesResumeCursor(t *testing.T) {
	for _, pty := range []bool{false, true} {
		name := "pipe"
		if pty {
			name = "terminal"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newProcessCase(t, pty)
			f.link.frames = []domain.ViewerFrame{{Seq: 1, Output: []byte("ab")}}
			ctx := authctxtest.WithCustomer(t.Context(), f.principal, f.tenantID, public.DefaultOwnerPermissions()...)
			w, err := f.svc.Open(ctx, f.ID)
			if err != nil {
				t.Fatal(err)
			}
			p, err := w.Attach(ctx, f.trm.Ref, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer p.Detach()
			before := p.Offsets()
			read, cancel := context.WithCancel(ctx)
			defer cancel()
			f.link.onRead = cancel
			var rejected bool
			for o, e := range p.Output(read) {
				if !errors.Is(e, context.Canceled) || len(o.Data) != 0 {
					t.Fatalf("delivery: %v %v", o, e)
				}
				rejected = true
			}
			if !rejected || !maps.Equal(before, p.Offsets()) {
				t.Fatalf("undelivered output moved cursor: %v -> %v", before, p.Offsets())
			}
			f.link.onRead = nil
			next, err := w.Attach(ctx, p.Ref(), p.Offsets())
			if err != nil {
				t.Fatal(err)
			}
			defer next.Detach()
			for o, e := range next.Output(ctx) {
				if e != nil || string(o.Data) != "ab" {
					t.Fatal(o, e)
				}
				return
			}
			t.Fatal("missing resumed output")
		})
	}
}

func TestWaitRechecksAccessForStoredFailures(t *testing.T) {
	for _, r := range []domain.TerminalResult{{Result: domain.ResultLost}, {Result: domain.ResultStartFailed, FailureReason: "not found"}} {
		t.Run(string(r.Result), func(t *testing.T) {
			t.Parallel()
			f := newProcessCase(t, false)
			ctx := authctxtest.WithCustomer(t.Context(), f.principal, f.tenantID, public.DefaultOwnerPermissions()...)
			w, err := f.svc.Open(ctx, f.ID)
			if err != nil {
				t.Fatal(err)
			}
			p, err := w.Attach(ctx, f.trm.Ref, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer p.Detach()
			f.complete(t, r)
			// Permit observation and the record lookup, then withdraw before delivery.
			f.svc.Flags = &deliveryGate{Evaluator: f.svc.Flags, allowed: 2}
			state, err := p.Wait(ctx)
			if state != nil {
				t.Fatal("delivered a revoked result")
			}
			_ = apperrtest.RequireCode(t, err, public.CodeFeatureBlocked)
		})
	}
}

func TestRPCOutputChecksAccessAfterRemoteRead(t *testing.T) {
	for _, pty := range []bool{false, true} {
		name := "pipe"
		if pty {
			name = "pty"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newProcessCase(t, pty)
			ctx := teamManager(t.Context(), f.tenantID)
			f.link.frames = []domain.ViewerFrame{{Seq: 1, Output: []byte("screen")}}
			f.link.onRead = func() { f.svc.Flags = &deliveryGate{Evaluator: f.svc.Flags} }
			if pty {
				frame, err := f.svc.ReadProcessViewer(ctx, f.trm, 0)
				_ = apperrtest.RequireCode(t, err, public.CodeFeatureBlocked)
				if len(frame.Output) != 0 {
					t.Fatal("returned PTY output after withdrawal")
				}
				return
			}
			out, err := f.svc.ReadProcessOutput(ctx, f.trm, public.StreamStdout, 0, 2)
			_ = apperrtest.RequireCode(t, err, public.CodeFeatureBlocked)
			if len(out.Data) != 0 {
				t.Fatal("returned pipe bytes after withdrawal")
			}
		})
	}
}

func TestRevocationBetweenPipeChannelsDoesNotConsumeNextChunk(t *testing.T) {
	t.Parallel()
	f := newProcessCase(t, false)
	ctx := authctxtest.WithCustomer(t.Context(), f.principal, f.tenantID, public.DefaultOwnerPermissions()...)
	w, err := f.svc.Open(ctx, f.ID)
	if err != nil {
		t.Fatal(err)
	}
	p, err := w.Attach(ctx, f.trm.Ref, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Detach()
	var read, revoked bool
	for o, e := range p.Output(ctx) {
		if !read {
			if e != nil || o.Stream != public.StreamStdout || string(o.Data) != "ab" {
				t.Fatal(o, e)
			}
			read = true
			f.revoke(t, f.tenantID, f.workspaceFixture)
			continue
		}
		if len(o.Data) > 0 || !errors.Is(e, public.ErrAccessRevoked) {
			t.Fatal("delivered stale second channel", o, e)
		}
		revoked = true
	}
	if !revoked || p.Offsets()[public.StreamStdout] != 2 || p.Offsets()[public.StreamStderr] != 0 {
		t.Fatal("invalid cursors after revocation", p.Offsets())
	}
}
