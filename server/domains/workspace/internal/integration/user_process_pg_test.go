package integration_test

import (
	"context"
	"errors"
	"io/fs"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

type processLink struct {
	*fakeDaemon
	data    string
	offset  int64
	eof     bool
	readErr error
	onRead  func()
}

type processCase struct {
	*workspaceCase
	link      *processLink
	svc       *process.Service
	execution domain.Execution
	principal uuid.UUID
}

func (d *processLink) ReadOutput(_ context.Context, r process.ReadOutputRequest) (domain.OutputChunk, error) {
	if d.onRead != nil {
		d.onRead()
	}
	if d.readErr != nil {
		return domain.OutputChunk{}, d.readErr
	}
	if r.Offset >= int64(len(d.data)) {
		return domain.OutputChunk{Offset: r.Offset, NextOffset: r.Offset, EOF: d.eof}, nil
	}
	start := max(d.offset, r.Offset)
	if start >= int64(len(d.data)) {
		return domain.OutputChunk{Offset: start, NextOffset: start, EOF: d.eof}, nil
	}
	end := min(start+2, int64(len(d.data)))
	return domain.OutputChunk{Data: []byte(d.data[start:end]), Segments: stdoutSegment(int(end - start)), Offset: start, NextOffset: end, EOF: end == int64(len(d.data))}, nil
}

func newProcessCase(t *testing.T, _ bool) *processCase {
	t.Helper()
	p := newWorkspaceCase(t)
	p.daemon.pty = true
	execution, err := p.svc.Launch(tenantMember(t.Context(), p.tenantID), process.LaunchInput{
		TenantID: p.tenantID, WorkspaceID: p.ID, ExecutionID: domain.NewExecutionID(), Script: "true",
	})
	if err != nil {
		t.Fatal(err)
	}
	d := &processLink{fakeDaemon: p.daemon, data: "abcd"}
	svc := process.New(process.Dependencies{
		Base: p.svc.processService.Base, Daemon: d, Events: p.events,
		Terminals: p.termAdapter, ToolIndex: p.toolIndex, Routes: d.routeLookup,
	})
	return &processCase{workspaceCase: p, link: d, svc: svc, execution: execution, principal: execution.Initiator}
}

func (p *processCase) initiator(t *testing.T) context.Context {
	t.Helper()
	return authctxtest.WithCustomer(t.Context(), p.principal, p.tenantID, public.PermUse)
}

func attachProcess(ctx context.Context, t *testing.T, svc *process.Service, execution domain.Execution, from int64) public.Process {
	t.Helper()
	ws, err := svc.Open(ctx, execution.WorkspaceID)
	if err != nil {
		t.Fatal(err)
	}
	proc, err := ws.Attach(ctx, execution.ID, from)
	if err != nil || proc.ExecutionID() != execution.ID || execution.ID.IsZero() {
		t.Fatalf("attach: %v", err)
	}
	return proc
}

func (p *processCase) complete(t *testing.T, r domain.ExecutionResult) {
	t.Helper()
	if r.Result == domain.ResultLost {
		requireResult(t, p.expireAndSweepLost(t, p.execution.ID), domain.ResultLost)
		return
	}
	if _, err := p.workspaceCase.svc.RecordExit(t.Context(), process.RecordExitInput{
		TenantID: p.tenantID, WorkspaceID: p.ID, CredentialID: p.credentialID,
		ExecutionID: p.execution.ID, BootSequence: p.execution.BootSequence,
		EventID: "event-" + p.execution.ID.String(),
		Result:  r,
	}); err != nil {
		t.Fatal(err)
	}
}

func drained(ctx context.Context, t *testing.T, proc public.Process) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	for out, err := range proc.Output(ctx) {
		t.Fatalf("after EOF: %+v %v", out, err)
	}
}

func TestUserProcessReadsOutputAndWaitsIndependently(t *testing.T) {
	t.Parallel()
	p := newProcessCase(t, true)
	ctx := p.initiator(t)
	proc := attachProcess(ctx, t, p.svc, p.execution, 1)
	p.complete(t, domain.ExecutionResult{Result: domain.ResultExit, ExitCode: new(int32(23)), StdoutOffset: new(int64(4))})
	state, err := proc.Wait(ctx)
	if err != nil || state.ExitCode != 23 || state.Success() {
		t.Fatalf("exit %+v, %v", state, err)
	}
	if got := readProcessFrame(ctx, t, proc, nil); got.Offset != 1 || string(got.Data) != "bc" {
		t.Fatal(got)
	}
	if proc.Offset() != 3 {
		t.Fatalf("offset = %d, want 3", proc.Offset())
	}
	read, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var tail strings.Builder
	for chunk, readErr := range proc.Output(read) {
		if readErr != nil {
			t.Fatal(readErr)
		}
		tail.Write(chunk.Data)
		readProcessFrame(ctx, t, proc, public.ErrAlreadyReading)
	}
	if got := tail.String(); got != "d" {
		t.Fatalf("tail = %q, want %q", got, "d")
	}
	drained(ctx, t, proc)
	drained(ctx, t, attachProcess(ctx, t, p.svc, p.execution, proc.Offset()))
}

func TestUserProcessReportsMissingOutputAndUnknownResults(t *testing.T) {
	for name, tc := range map[string]struct {
		r          domain.ExecutionResult
		wait, read error
	}{
		"unknown":          {domain.ExecutionResult{Result: domain.ResultLost}, public.ErrOutcomeUnknown, public.ErrOutcomeUnknown},
		"never started":    {domain.ExecutionResult{Result: domain.ResultStartFailed, FailureReason: "not found"}, public.ErrStartFailed, public.ErrStartFailed},
		"missing bytes":    {domain.ExecutionResult{Result: domain.ResultExit, ExitCode: new(int32), StdoutOffset: new(int64(1))}, nil, public.ErrOutputLost},
		"no final offsets": {domain.ExecutionResult{Result: domain.ResultDied}, nil, public.ErrOutputLost},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newProcessCase(t, true)
			ctx := p.initiator(t)
			p.link.data = ""
			p.link.eof = true
			proc := attachProcess(ctx, t, p.svc, p.execution, 0)
			p.complete(t, tc.r)
			state, err := proc.Wait(ctx)
			if !errors.Is(err, tc.wait) || tc.wait != nil && state != nil {
				t.Fatalf("Wait returned %+v %v", state, err)
			}
			readProcessFrame(ctx, t, proc, tc.read)
		})
	}
}

func TestUserProcessResumesByOffsetAndDoesNotRetryUncertainInput(t *testing.T) {
	t.Parallel()
	p := newProcessCase(t, true)
	ctx := p.initiator(t)
	proc := attachProcess(ctx, t, p.svc, p.execution, 0)
	if got := readProcessFrame(ctx, t, proc, nil); string(got.Data) != "ab" || got.Offset != 0 || proc.Offset() != 2 {
		t.Fatal(got)
	}
	again := attachProcess(ctx, t, p.svc, p.execution, proc.Offset())
	if got := readProcessFrame(ctx, t, again, nil); got.Offset != 2 || string(got.Data) != "cd" || again.Offset() != 4 {
		t.Fatal(got)
	}
	p.daemon.writeReplies = []writeReply{{outcome: domain.WriteUnknown}, {outcome: domain.WriteOK}}
	if err := proc.SendInput(ctx, []byte("foo")); !errors.Is(err, public.ErrOutcomeUnknown) {
		t.Fatalf("SendInput = %v, want ErrOutcomeUnknown", err)
	}
	if len(p.daemon.writes) != 1 {
		t.Fatalf("uncertain input retried: %d writes", len(p.daemon.writes))
	}
	proc.Detach()
	proc.Detach()
	if !errors.Is(proc.SendInput(ctx, []byte("late")), public.ErrDetached) || len(p.daemon.writes) != 1 {
		t.Fatal("a detached handle still controlled the terminal")
	}
	if err := proc.Kill(ctx); !errors.Is(err, public.ErrDetached) || len(p.daemon.kills) != 0 {
		t.Fatal(err)
	}
	if err := again.Kill(ctx); err != nil || len(p.daemon.kills) != 1 {
		t.Fatal(err)
	}
	again.Detach()
}

func TestUserProcessDetachAndCancellationDoNotKill(t *testing.T) {
	t.Parallel()
	p := newProcessCase(t, true)
	ctx := p.initiator(t)
	p.link.data = ""
	proc := attachProcess(ctx, t, p.svc, p.execution, 0)
	waiting, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if _, err := proc.Wait(waiting); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	done := make(chan error, 2)
	go func() { _, err := proc.Wait(ctx); done <- err }()
	go func() {
		for _, err := range proc.Output(ctx) {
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
	if len(p.daemon.kills) != 0 || proc.Offset() != attachProcess(ctx, t, p.svc, p.execution, 0).Offset() {
		t.Fatal("detaching changed the terminal or cursor")
	}
}

func TestUserProcessOutputGapAndRestart(t *testing.T) {
	t.Parallel()
	p := newProcessCase(t, true)
	ctx := p.initiator(t)
	p.link.offset = 2
	proc := attachProcess(ctx, t, p.svc, p.execution, 0)
	if got := readProcessFrame(ctx, t, proc, nil); got.Lost != 2 || got.Offset != 2 || string(got.Data) != "cd" {
		t.Fatalf("gap frame = %+v, want Lost=2 Offset=2 Data=cd", got)
	}
	p.link.readErr = process.ErrBootChanged
	readProcessFrame(ctx, t, proc, public.ErrWorkspaceRestarted)
	p.link.readErr = process.ErrNotConnected
	readProcessFrame(ctx, t, proc, public.ErrWorkspaceOffline)
	if proc.Offset() != 4 {
		t.Fatalf("offset changed after errors: %d", proc.Offset())
	}
}

func TestUserProcessLiveEmptyReadsWaitForEvidence(t *testing.T) {
	t.Parallel()
	p := newProcessCase(t, true)
	ctx := p.initiator(t)
	proc := attachProcess(ctx, t, p.svc, p.execution, 0)
	p.link.data = ""
	read, cancel := context.WithTimeout(ctx, 80*time.Millisecond)
	defer cancel()
	var stopped error
	for _, err := range proc.Output(read) {
		stopped = err
		break
	}
	if !errors.Is(stopped, context.DeadlineExceeded) {
		t.Fatalf("empty feed incorrectly ended: %v", stopped)
	}
	p.complete(t, domain.ExecutionResult{Result: domain.ResultLost})
	readProcessFrame(ctx, t, proc, public.ErrOutcomeUnknown)
	if state, err := proc.Wait(ctx); state != nil || !errors.Is(err, public.ErrOutcomeUnknown) {
		t.Fatal("lost became an exit status")
	}
}

func TestUserProcessDrainAfterExitKeepsTruncationVisible(t *testing.T) {
	t.Parallel()
	p := newProcessCase(t, true)
	ctx := p.initiator(t)
	proc := attachProcess(ctx, t, p.svc, p.execution, 2)
	p.complete(t, domain.ExecutionResult{Result: domain.ResultExit, ExitCode: new(int32), StdoutOffset: new(int64(4)), OutputMayBeIncomplete: true})
	state, err := proc.Wait(ctx)
	if err != nil || !state.Success() || !state.OutputIncomplete {
		t.Fatal("output loss changed exit status or became invisible")
	}
	if got := readProcessFrame(ctx, t, proc, nil); string(got.Data) != "cd" {
		t.Fatal(got)
	}
	readProcessFrame(ctx, t, proc, public.ErrOutputLost)
}

func TestUserProcessRejectsInvalidOffsetAndOversizedInput(t *testing.T) {
	t.Parallel()
	p := newProcessCase(t, true)
	ctx := p.initiator(t)
	ws, err := p.svc.Open(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ws.Attach(ctx, p.execution.ID, -1); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("negative offset = %v, want fs.ErrInvalid", err)
	}
	proc := attachProcess(ctx, t, p.svc, p.execution, 0)
	if err := proc.SendInput(ctx, make([]byte, domain.MaxWriteBytes+1)); !errors.Is(err, public.ErrUnsupported) || len(p.daemon.writes) != 0 {
		t.Fatal("silently split or truncated oversized input")
	}
}

func TestReplacedTerminalCannotReceiveInput(t *testing.T) {
	t.Parallel()
	c := newProcessCase(t, true)
	ctx := c.initiator(t)
	p := attachProcess(ctx, t, c.svc, c.execution, 0)
	replacement := c.execution
	replacement.CreatedAt = replacement.CreatedAt.Add(time.Microsecond)
	replaceAttempt(ctx, t, c.redis, replacement, c.daemon.epoch)
	key := spi.ProcessKey{WorkspaceID: c.ID, ExecutionID: c.execution.ID}
	info, err := c.svc.GetProcess(ctx, key)
	if err != nil || info.ProcessKey != key || info.Initiator != replacement.Initiator {
		t.Fatal("fresh lookup did not observe the replacement terminal", err)
	}
	if err := p.SendInput(ctx, []byte("must not arrive")); !errors.Is(err, public.ErrProcessNotFound) {
		t.Fatalf("old writer: %v", err)
	}
	p.Detach()
	if len(c.link.writes) != 0 {
		t.Fatal("old process handle changed its replacement")
	}
}

func readProcessFrame(ctx context.Context, t *testing.T, proc public.Process, want error) public.Output {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	for out, err := range proc.Output(ctx) {
		if !errors.Is(err, want) || want != nil && (len(out.Data) != 0 || out.Offset != 0 || out.EOF) {
			t.Fatalf("output = %+v, error = %v, want %v", out, err, want)
		}
		return out
	}
	t.Fatal("unexpected EOF")
	return public.Output{}
}

func TestProcessDispatchRejectsZeroCredential(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	ctx := tenantMember(t.Context(), p.tenantID)
	delete(p.daemon.credentials, p.ID)
	_, err := p.svc.SpawnProcess(ctx, p.ID, public.CommandSpec{Script: "never"})
	if !errors.Is(err, public.ErrWorkspaceOffline) || len(p.daemon.spawns) != 0 || p.events.Len() != 0 {
		t.Fatal("a machine without a credential reached the daemon", err)
	}
}

func TestKillRechecksOpeningRevisionAfterRegistrationLock(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	id := p.ID
	ctx, cancel := context.WithTimeout(tenantMember(t.Context(), p.tenantID), 5*time.Second)
	defer cancel()
	w, err := p.svc.Open(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := w.Command("once").Spawn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Detach()
	execution := p.storedExecution(t, p.tenantID, p.daemon.spawns[0].ExecutionID)
	if execution.ID != handle.ExecutionID() {
		t.Fatal("handle does not identify the stored attempt")
	}
	key := spi.ProcessKey{WorkspaceID: id, ExecutionID: execution.ID}
	_, err = p.svc.RequestKill(t.Context(), key)
	_ = apperrtest.RequireCode(t, err, authctx.CodeUnauthenticated)

	err = p.whileHolding(t, func(c context.Context, tx db.Tx) error {
		record, e := p.store.LockRegistration(c, tx, p.tenantID, id)
		if e != nil {
			return e
		}
		for _, change := range []domain.Change{domain.Disable, domain.Enable} {
			if e = record.Apply(change, ""); e != nil {
				return e
			}
			if record, e = p.store.UpdateRegistration(c, tx, record); e != nil {
				return e
			}
		}
		return nil
	}, func() error { return handle.Kill(ctx) }, func() {})
	if !errors.Is(err, public.ErrWorkspaceRestarted) || !errors.Is(handle.Kill(ctx), public.ErrWorkspaceRestarted) {
		t.Fatal("an old handle survived a pause", err)
	}
	if p.storedExecution(t, p.tenantID, execution.ID) != execution || len(p.daemon.kills) != 0 || p.events.Len() != 0 {
		t.Fatal("a stale stop changed the original execution")
	}
	fresh, err := p.svc.RequestKill(ctx, key)
	if err != nil || fresh.Outcome != nil || len(p.daemon.kills) != 1 || p.daemon.kills[0].ExecutionID != execution.ID {
		t.Fatal("a newly authorized stop did not reach the original execution", err)
	}
}
