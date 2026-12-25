package integration_test

import (
	"context"
	"errors"
	"maps"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

type processLink struct {
	*fakeDaemon
	data    map[domain.Channel]string
	frames  []domain.ViewerFrame
	updates []process.UpdateViewerInput
	readErr error
	onRead  func()
}

type processCase struct {
	*workspaceCase
	link      *processLink
	svc       *process.Service
	trm       domain.Terminal
	principal uuid.UUID
}

func (d *processLink) ReadOutput(_ context.Context, r process.ReadOutputRequest) (domain.OutputChunk, error) {
	if d.onRead != nil {
		d.onRead()
	}
	if d.readErr != nil {
		return domain.OutputChunk{}, d.readErr
	}
	data := d.data[r.Channel]
	if r.Offset >= int64(len(data)) {
		return domain.OutputChunk{NextOffset: r.Offset}, nil
	}
	end := min(r.Offset+2, int64(len(data)))
	return domain.OutputChunk{Data: []byte(data[r.Offset:end]), NextOffset: end}, nil
}

func (d *processLink) ReadViewer(_ context.Context, _ domain.Terminal, after uint64) (domain.ViewerFrame, error) {
	if d.onRead != nil {
		d.onRead()
	}
	if d.readErr != nil {
		return domain.ViewerFrame{}, d.readErr
	}
	if after >= uint64(len(d.frames)) {
		return domain.ViewerFrame{}, nil
	}
	return d.frames[after], nil
}

func (d *processLink) UpdateViewer(_ context.Context, _ domain.Terminal, in process.UpdateViewerInput) error {
	d.updates = append(d.updates, in)
	return nil
}

func newProcessCase(t *testing.T, interactive bool) *processCase {
	t.Helper()
	p := newWorkspaceCase(t)
	p.daemon.pty = interactive
	size := domain.PTYSize{}
	if interactive {
		size = domain.PTYSize{Rows: 24, Cols: 80}
	}
	trm, err := p.svc.Launch(teamManager(t.Context(), p.tenantID), process.LaunchInput{TenantID: p.tenantID, WorkspaceID: p.ID, TerminalID: domain.NewTerminalID(), Argv: []string{"true"}, PTY: size})
	if err != nil {
		t.Fatal(err)
	}
	d := &processLink{fakeDaemon: p.daemon, data: map[domain.Channel]string{domain.ChannelStdout: "abcd", domain.ChannelStderr: "efg"}}
	svc := process.New(process.Dependencies{Base: p.svc.terminalService.Base, Daemon: d, Viewers: d, Keyring: p.keyring, Timing: process.Timing{WriteRetry: time.Millisecond}})
	return &processCase{workspaceCase: p, link: d, svc: svc, trm: trm, principal: uuid.NewV7()}
}

func (p *processCase) bind(t *testing.T, from public.Offsets) public.Process {
	t.Helper()
	proc, err := p.svc.BindProcess(p.trm, from, p.principal)
	if err != nil || proc.Ref() != p.trm.Ref || proc.Ref() == "" {
		t.Fatalf("bind: %v", err)
	}
	return proc
}

func (p *processCase) complete(t *testing.T, r domain.TerminalResult) {
	t.Helper()
	if _, err := p.workspaceCase.svc.RecordExit(t.Context(), process.RecordExitInput{TenantID: p.tenantID, CredentialID: p.credentialID, TerminalID: p.trm.ID, Result: r}); err != nil {
		t.Fatal(err)
	}
}

func nextOutput(t *testing.T, proc public.Process, want error) public.Output {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	for out, err := range proc.Output(ctx) {
		if !errors.Is(err, want) {
			t.Fatalf("read error %v, want %v", err, want)
		}
		return out
	}
	t.Fatal("unexpected EOF")
	return public.Output{}
}

func drained(t *testing.T, proc public.Process) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	for out, err := range proc.Output(ctx) {
		t.Fatalf("after EOF: %+v %v", out, err)
	}
}

func TestUserProcessReadsBothPipesAndWaitsIndependently(t *testing.T) {
	t.Parallel()
	p := newProcessCase(t, false)
	from := public.Offsets{public.StreamStdout: 1, public.StreamStderr: 2}
	proc := p.bind(t, from)
	from[public.StreamStdout] = 0
	p.complete(t, domain.TerminalResult{Result: domain.ResultExit, ExitCode: new(int32(23)), StdoutOffset: new(int64(4)), StderrOffset: new(int64(3))})
	state, err := proc.Wait(t.Context())
	if err != nil || state.ExitCode != 23 || state.Success() {
		t.Fatalf("exit %+v, %v", state, err)
	}
	if got := nextOutput(t, proc, nil); got.Stream != public.StreamStdout || got.Offset != 1 || string(got.Data) != "bc" {
		t.Fatal(got)
	}
	saved := proc.Offsets()
	saved[public.StreamStdout] = 0
	got := map[public.Stream]string{}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	for chunk, readErr := range proc.Output(ctx) {
		if readErr != nil {
			t.Fatal(readErr)
		}
		got[chunk.Stream] += string(chunk.Data)
		nextOutput(t, proc, public.ErrAlreadyReading)
	}
	if got[public.StreamStdout] != "d" || got[public.StreamStderr] != "g" {
		t.Fatal(got)
	}
	drained(t, proc)
	drained(t, p.bind(t, proc.Offsets()))
	for _, unsupported := range []error{proc.SendInput(ctx, []byte("x")), proc.CloseStdin(ctx), proc.Resize(ctx, public.TerminalSize{Rows: 1, Columns: 1})} {
		if !errors.Is(unsupported, public.ErrUnsupported) {
			t.Fatal(unsupported)
		}
	}
}

func TestUserProcessReportsMissingOutputAndUnknownResults(t *testing.T) {
	for name, tc := range map[string]struct {
		r          domain.TerminalResult
		wait, read error
	}{
		"unknown":          {domain.TerminalResult{Result: domain.ResultLost}, public.ErrOutcomeUnknown, public.ErrOutcomeUnknown},
		"never started":    {domain.TerminalResult{Result: domain.ResultStartFailed, FailureReason: "not found"}, public.ErrStartFailed, public.ErrStartFailed},
		"missing bytes":    {domain.TerminalResult{Result: domain.ResultExit, ExitCode: new(int32), StdoutOffset: new(int64(1)), StderrOffset: new(int64)}, nil, public.ErrOutputLost},
		"no final offsets": {domain.TerminalResult{Result: domain.ResultDied}, nil, public.ErrOutputLost},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newProcessCase(t, false)
			p.link.data = nil
			proc := p.bind(t, nil)
			p.complete(t, tc.r)
			state, err := proc.Wait(t.Context())
			if !errors.Is(err, tc.wait) || tc.wait != nil && state != nil {
				t.Fatalf("Wait returned %+v %v", state, err)
			}
			nextOutput(t, proc, tc.read)
		})
	}
}

func TestUserProcessViewerResumesBySequenceAndScopesControls(t *testing.T) {
	t.Parallel()
	p := newProcessCase(t, true)
	proc := p.bind(t, nil)
	ctx := t.Context()
	p.link.frames = []domain.ViewerFrame{{Seq: 1, Size: p.trm.PTY}, {Seq: 2, Output: []byte("one")}, {Seq: 3, Size: p.trm.PTY}, {Seq: 4, Output: []byte("next")}, {EOF: true}}
	if got := nextOutput(t, proc, nil); got.Stream != public.StreamTerminal || string(got.Data) != "one" || got.Offset != 2 || proc.Offsets()[public.StreamTerminal] != 2 {
		t.Fatal(got)
	}
	again := p.bind(t, proc.Offsets())
	if got := nextOutput(t, again, nil); got.Offset != 4 || string(got.Data) != "next" {
		t.Fatal(got)
	}
	drained(t, again)
	if err := proc.CloseStdin(ctx); !errors.Is(err, public.ErrUnsupported) || len(p.daemon.writes) != 0 {
		t.Fatal("closing input sent a command to a PTY")
	}
	p.daemon.writeReplies = []writeReply{{outcome: domain.WriteUnknown}, {outcome: domain.WriteOK}, {outcome: domain.WriteOK}}
	for range 2 {
		if err := proc.SendInput(ctx, []byte("foo")); err != nil {
			t.Fatal(err)
		}
	}
	writes := p.daemon.writes
	if len(writes) != 3 || writes[0].WriteID == uuid.Nil() || writes[0].WriteID != writes[1].WriteID || writes[2].WriteID == writes[1].WriteID {
		t.Fatal("write identity changed across retries or leaked to a new write")
	}
	size := public.TerminalSize{Rows: 30, Columns: 90}
	for _, v := range []public.Process{proc, again} {
		if err := v.Resize(ctx, size); err != nil {
			t.Fatal(err)
		}
	}
	proc.Detach()
	proc.Detach()
	u := p.link.updates
	if len(u) != 3 || u[0].ViewerID == u[1].ViewerID || u[0].PrincipalID != p.principal || u[0].Size.Cols != 90 || !u[2].Detach || u[2].ViewerID != u[0].ViewerID || u[2].Seq <= u[0].Seq || u[2].PrincipalID != p.principal {
		t.Fatalf("updates: %+v", u)
	}
	if err := proc.Kill(ctx); !errors.Is(err, public.ErrDetached) || len(p.daemon.kills) != 0 {
		t.Fatal(err)
	}
	if err := again.Kill(ctx); err != nil || len(p.daemon.kills) != 1 {
		t.Fatal(err)
	}
}

func TestUserProcessDetachAndCancellationDoNotKill(t *testing.T) {
	t.Parallel()
	p := newProcessCase(t, false)
	p.link.data = nil
	proc := p.bind(t, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := proc.Wait(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	done := make(chan error, 2)
	go func() { _, err := proc.Wait(t.Context()); done <- err }()
	go func() {
		for _, err := range proc.Output(t.Context()) {
			done <- err
			return
		}
		done <- nil
	}()
	proc.Detach()
	for range 2 {
		select {
		case err := <-done:
			if !errors.Is(err, public.ErrDetached) {
				t.Fatal(err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("detach did not unblock the caller")
		}
	}
	if len(p.daemon.kills) != 0 || !maps.Equal(proc.Offsets(), p.bind(t, nil).Offsets()) {
		t.Fatal("detaching changed the terminal or cursor")
	}
}

func TestUserProcessViewerGapAndRestart(t *testing.T) {
	t.Parallel()
	p := newProcessCase(t, true)
	p.link.frames = []domain.ViewerFrame{{SnapshotRequired: true}}
	proc := p.bind(t, nil)
	nextOutput(t, proc, public.ErrOutputLost)
	p.link.readErr = process.ErrBootChanged
	nextOutput(t, proc, public.ErrWorkspaceRestarted)
	p.link.readErr = process.ErrNotConnected
	nextOutput(t, proc, public.ErrWorkspaceOffline)
	if proc.Offsets()[public.StreamTerminal] != 0 {
		t.Fatal("gap changed the cursor")
	}
}

func TestUserProcessLiveEmptyReadsWaitForEvidence(t *testing.T) {
	for _, pty := range []bool{false, true} {
		name := "pipes"
		if pty {
			name = "pty"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newProcessCase(t, pty)
			proc := p.bind(t, nil)
			p.link.data = nil
			ctx, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
			defer cancel()
			var stopped error
			for _, err := range proc.Output(ctx) {
				stopped = err
				break
			}
			if !errors.Is(stopped, context.DeadlineExceeded) {
				t.Fatalf("empty feed incorrectly ended: %v", stopped)
			}
			p.complete(t, domain.TerminalResult{Result: domain.ResultLost})
			nextOutput(t, proc, public.ErrOutcomeUnknown)
			if state, err := proc.Wait(t.Context()); state != nil || !errors.Is(err, public.ErrOutcomeUnknown) {
				t.Fatal("lost became an exit status")
			}
		})
	}
}

func TestUserProcessDrainAfterExitKeepsTruncationVisible(t *testing.T) {
	t.Parallel()
	p := newProcessCase(t, false)
	proc := p.bind(t, public.Offsets{public.StreamStdout: 2, public.StreamStderr: 3})
	p.complete(t, domain.TerminalResult{Result: domain.ResultExit, ExitCode: new(int32), StdoutOffset: new(int64(4)), StderrOffset: new(int64(3)), OutputMayBeIncomplete: true})
	state, err := proc.Wait(t.Context())
	if err != nil || !state.Success() || !state.OutputIncomplete {
		t.Fatal("output loss changed exit status or became invisible")
	}
	if got := nextOutput(t, proc, nil); string(got.Data) != "cd" {
		t.Fatal(got)
	}
	nextOutput(t, proc, public.ErrOutputLost)
}

func TestUserProcessRejectsIncompatibleCursorsAndUncertainInput(t *testing.T) {
	t.Parallel()
	p := newProcessCase(t, true)
	for _, from := range []public.Offsets{{public.StreamTerminal: -1}, {public.StreamStderr: 0}} {
		if _, err := p.svc.BindProcess(p.trm, from, p.principal); !errors.Is(err, public.ErrUnsupported) {
			t.Fatalf("invalid cursor %v: %v", from, err)
		}
	}
	proc := p.bind(t, nil)
	if err := proc.Resize(t.Context(), public.TerminalSize{Rows: domain.MaxPTYDimension + 1, Columns: 1}); !errors.Is(err, public.ErrUnsupported) || len(p.link.updates) != 0 {
		t.Fatal("sent an invalid size")
	}
	if err := proc.SendInput(t.Context(), make([]byte, domain.MaxWriteBytes+1)); !errors.Is(err, public.ErrUnsupported) || len(p.daemon.writes) != 0 {
		t.Fatal("silently split or truncated oversized input")
	}
	p.daemon.writeReplies = []writeReply{{outcome: domain.WriteUnknown}, {outcome: domain.WriteUnknown}, {outcome: domain.WriteUnknown}}
	if err := proc.SendInput(t.Context(), []byte("x")); !errors.Is(err, public.ErrOutcomeUnknown) {
		t.Fatal(err)
	}
	for _, w := range p.daemon.writes {
		if w.WriteID != p.daemon.writes[0].WriteID {
			t.Fatal("uncertain input replayed as a new write")
		}
	}
}

func TestReplacedInteractiveProcessCannotReceiveInputOrResize(t *testing.T) {
	t.Parallel()
	c := newProcessCase(t, true)
	p := c.bind(t, nil)
	ctx := t.Context()
	if _, err := c.db.OpenSuperuser(t).Exec(ctx, `UPDATE public.ws_terminals SET created_at=created_at+interval '1 second' WHERE id=$1`, c.trm.ID.UUID()); err != nil {
		t.Fatal(err)
	}
	if err := p.SendInput(ctx, []byte("must not arrive")); !errors.Is(err, public.ErrProcessNotFound) {
		t.Fatalf("old writer: %v", err)
	}
	if err := p.Resize(ctx, public.TerminalSize{Rows: 80, Columns: 120}); !errors.Is(err, public.ErrProcessNotFound) {
		t.Fatalf("old viewer: %v", err)
	}
	p.Detach()
	if len(c.link.updates) != 0 || len(c.link.writes) != 0 {
		t.Fatal("old process handle changed its replacement")
	}
}

func TestSequentialPTYReattachmentKeepsViewerHistoryBounded(t *testing.T) {
	t.Parallel()
	p := newProcessCase(t, true)
	var prior process.UpdateViewerInput
	for range 300 {
		proc := p.bind(t, nil)
		if err := proc.Resize(t.Context(), public.TerminalSize{Rows: 30, Columns: 90}); err != nil {
			t.Fatal(err)
		}
		proc.Detach()
		updates := p.link.updates
		if len(updates) != 2 || !updates[1].Detach || updates[1].Session != updates[0].Session || updates[1].ViewerID != updates[0].ViewerID {
			t.Fatal("missing ordered detach")
		}
		if prior.Session > 0 && (updates[0].ViewerID != prior.ViewerID || updates[0].Session <= prior.Session) {
			t.Fatal("reattachment consumed a new slot or accepted an old session")
		}
		prior = updates[1]
		p.link.updates = nil
	}
}
