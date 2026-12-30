package public_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"iter"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

type executorFunc func(context.Context, public.CommandSpec) (public.Process, error)

type resultExecutor struct {
	executorFunc
	authorize func(context.Context) error
}

type localProcess struct {
	public.Process
	id    public.ExecutionID
	cmd   *exec.Cmd
	in    io.WriteCloser
	out   chan public.Output
	done  chan struct{}
	state *public.ProcessState
}

type childWriter struct {
	p      *localProcess
	offset int64
	ctx    context.Context
}

type observedProcess struct {
	public.Process
	id                public.ExecutionID
	stream            iter.Seq2[public.Output, error]
	state             *public.ProcessState
	waitErr           error
	inputErr          error
	killErr           error
	closeErr          error
	closed            atomic.Int32
	inputStarted      chan struct{}
	killStarted       chan struct{}
	sendUntilCanceled bool
	waitBlock         bool
	killed            atomic.Int32
	waiting           atomic.Int32
	drained           atomic.Bool
	premature         atomic.Bool
}

type writerFunc func([]byte) (int, error)

// The test executable acts as a child process on every platform.
func TestCommandChild(_ *testing.T) {
	if os.Getenv("WORKSPACE_COMMAND_CHILD") != "1" {
		return
	}
	switch os.Args[len(os.Args)-1] {
	case "copy":
		_, _ = io.Copy(os.Stdout, os.Stdin)
	case "fail":
		_, _ = os.Stdout.WriteString("partial")
		os.Exit(17)
	case "block":
		_, _ = os.Stdout.WriteString("ready")
		time.Sleep(time.Minute)
	case "directory":
		dir, _ := os.Getwd()
		_, _ = os.Stdout.WriteString(dir + " " + os.Getenv("WORKSPACE_MARKER"))
	}
	os.Exit(0)
}

func (f executorFunc) Spawn(ctx context.Context, spec public.CommandSpec) (public.Process, error) {
	return f(ctx, spec)
}

func child(t *testing.T, action string) *public.Command {
	t.Helper()
	file, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	script := action
	return public.NewCommand(executorFunc(func(ctx context.Context, spec public.CommandSpec) (public.Process, error) {
		if spec.Timeout != 0 || spec.Script != script {
			return nil, public.ErrStartFailed
		}
		//nolint:gosec // G204: launch only this test binary as the child process.
		p := &localProcess{cmd: exec.CommandContext(context.WithoutCancel(ctx), file, "-test.run=^TestCommandChild$", "--", action), out: make(chan public.Output), done: make(chan struct{})}
		p.id = public.NewExecutionID()
		p.cmd.Dir = spec.Dir
		p.cmd.Env = append(os.Environ(), "WORKSPACE_COMMAND_CHILD=1")
		for k, v := range spec.Env {
			p.cmd.Env = append(p.cmd.Env, k+"="+v)
		}
		p.cmd.Stdout = &childWriter{p: p, ctx: t.Context()}
		if action == "copy" {
			pipe, pipeErr := p.cmd.StdinPipe()
			if pipeErr != nil {
				return nil, pipeErr
			}
			p.in = pipe
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := p.cmd.Start(); err != nil {
			return nil, err
		}
		t.Cleanup(func() { _ = p.cmd.Process.Kill(); <-p.done })
		go func() {
			_ = p.cmd.Wait()
			p.state = &public.ProcessState{TerminationReason: "exited", ExitCode: p.cmd.ProcessState.ExitCode()}
			close(p.out)
			close(p.done)
		}()
		return p, nil
	}), script)
}

func (w *childWriter) Write(b []byte) (int, error) {
	select {
	case w.p.out <- public.Output{Offset: w.offset, Data: slices.Clone(b), Segments: segment(len(b))}:
		w.offset += int64(len(b))
		return len(b), nil
	case <-w.ctx.Done():
		return 0, w.ctx.Err()
	}
}

func (p *localProcess) Output(ctx context.Context) iter.Seq2[public.Output, error] {
	return func(yield func(public.Output, error) bool) {
		for {
			select {
			case chunk, ok := <-p.out:
				if !ok || !yield(chunk, nil) {
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}
}

func (p *localProcess) ExecutionID() public.ExecutionID { return p.id }

func (p *localProcess) Wait(ctx context.Context) (*public.ProcessState, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-p.done:
		return p.state, nil
	}
}

func (p *localProcess) Kill(context.Context) error { return p.cmd.Process.Kill() }
func (p *localProcess) SendInput(_ context.Context, data []byte) error {
	_, err := p.in.Write(data)
	return err
}

func (p *localProcess) CloseInput(context.Context) error {
	if p.in == nil {
		return io.ErrClosedPipe
	}
	return p.in.Close()
}
func (p *localProcess) Detach() {}

func segment(n int) []public.OutputSegment {
	return []public.OutputSegment{{Stream: public.StreamStdout, Length: n}}
}

func TestCommandRunsExternalScriptAndDrainsOutput(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := child(t, "copy")
	input := strings.Repeat("stdin\n", 1000)
	cmd.Stdin = strings.NewReader(input)
	p, err := cmd.Spawn(ctx)
	if err == nil {
		t.Fatalf("Spawn with Stdin set should fail, got %v", p)
	}
	cmd2 := child(t, "directory")
	cmd2.Dir = t.TempDir()
	cmd2.Env = map[string]string{"WORKSPACE_MARKER": "set"}
	out, err := cmd2.Output(ctx)
	got, resolveErr := filepath.EvalSymlinks(strings.TrimSuffix(string(out), " set"))
	want, pathErr := filepath.EvalSymlinks(cmd2.Dir)
	if err != nil || resolveErr != nil || pathErr != nil || !bytes.HasSuffix(out, []byte(" set")) || got != want || !cmd2.State.Success() {
		t.Fatalf("directory and env: %q %v %v %v state=%+v", out, err, resolveErr, pathErr, cmd2.State)
	}
	if err = cmd2.Run(ctx); err == nil {
		t.Fatal("started a completed command again")
	}
}

func (e resultExecutor) AuthorizeCommandResult(ctx context.Context) error { return e.authorize(ctx) }

func TestSynchronousResultAuthorizationHonorsCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p := &observedProcess{id: public.NewExecutionID(), state: &public.ProcessState{TerminationReason: "exited"}, stream: func(yield func(public.Output, error) bool) {
		yield(public.Output{Data: []byte("done"), Segments: segment(4)}, nil)
	}}
	cmd := public.NewCommand(resultExecutor{
		executorFunc: func(context.Context, public.CommandSpec) (public.Process, error) { return p, nil },
		authorize: func(delivery context.Context) error {
			cancel()
			select {
			case <-delivery.Done():
				return delivery.Err()
			case <-time.After(time.Second):
				return errors.New("authorization ignored caller cancellation")
			}
		},
	}, "task")
	out, err := cmd.Output(ctx)
	if !errors.Is(err, context.Canceled) || out != nil || cmd.State != nil || p.killed.Load() != 0 {
		t.Fatalf("result after cancellation: %v, %d bytes, state %v, kills %d", err, len(out), cmd.State, p.killed.Load())
	}
}

func TestCommandDeniesCapturedOutputAtDelivery(t *testing.T) {
	p := &observedProcess{id: public.NewExecutionID(), state: &public.ProcessState{TerminationReason: "exited", ExitCode: 17}, stream: func(yield func(public.Output, error) bool) {
		yield(public.Output{Data: []byte("firstsecond"), Segments: segment(11)}, nil)
	}}
	cmd := public.NewCommand(resultExecutor{
		executorFunc: func(context.Context, public.CommandSpec) (public.Process, error) { return p, nil },
		authorize:    func(context.Context) error { return os.ErrPermission },
	}, "task")
	cmd.MaxCaptureBytes = 3
	out, err := cmd.Output(t.Context())
	if !p.drained.Load() || p.waiting.Load() != 1 || out != nil || cmd.State != nil || !errors.Is(err, os.ErrPermission) || errors.Is(err, public.ErrOutputTruncated) {
		t.Fatalf("denied delivery: got %d bytes, state %v, error %v", len(out), cmd.State, err)
	}
}

func TestCommandPreservesPartialOutputAndNonzeroExit(t *testing.T) {
	t.Parallel()
	cmd := child(t, "fail")
	out, err := cmd.Output(t.Context())
	exit, ok := errors.AsType[*public.ExitError](err)
	if !ok || exit.ProcessState != cmd.State || exit.ExitCode != 17 || string(out) != "partial" {
		t.Fatalf("output=%q state=%+v err=%v", out, cmd.State, err)
	}
}

func TestCommandCannotRetryAnUncertainStart(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	cmd := public.NewCommand(executorFunc(func(context.Context, public.CommandSpec) (public.Process, error) {
		calls.Add(1)
		return nil, public.ErrOutcomeUnknown
	}), "once")
	if err := cmd.Start(t.Context()); !errors.Is(err, public.ErrOutcomeUnknown) {
		t.Fatal(err)
	}
	if _, err := cmd.Spawn(t.Context()); err == nil || calls.Load() != 1 {
		t.Fatalf("started %d times: %v", calls.Load(), err)
	}
}

func TestCommandRejectsAnUnidentifiedProcessWithoutReplay(t *testing.T) {
	t.Parallel()
	var calls int
	cmd := public.NewCommand(executorFunc(func(context.Context, public.CommandSpec) (public.Process, error) {
		calls++
		return &observedProcess{}, nil
	}), "once")
	if p, err := cmd.Spawn(t.Context()); p != nil || cmd.Process != nil || !errors.Is(err, public.ErrOutcomeUnknown) {
		t.Fatalf("unidentified start: process=%v err=%v", p, err)
	}
	if err := cmd.Start(t.Context()); err == nil || calls != 1 {
		t.Fatalf("started %d times: %v", calls, err)
	}
}

func (w writerFunc) Write(b []byte) (int, error) { return w(b) }

func (p *observedProcess) ExecutionID() public.ExecutionID { return p.id }

func (p *observedProcess) Output(context.Context) iter.Seq2[public.Output, error] {
	return func(yield func(public.Output, error) bool) {
		defer p.drained.Store(true)
		if p.stream != nil {
			p.stream(yield)
		}
	}
}

func (p *observedProcess) Wait(ctx context.Context) (*public.ProcessState, error) {
	if !p.drained.Load() {
		p.premature.Store(true)
	}
	p.waiting.Add(1)
	if p.waitBlock {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return p.state, p.waitErr
}

func (p *observedProcess) SendInput(ctx context.Context, _ []byte) error {
	if p.inputStarted != nil {
		close(p.inputStarted)
	}
	if p.sendUntilCanceled {
		<-ctx.Done()
		return ctx.Err()
	}
	return p.inputErr
}

func (p *observedProcess) CloseInput(context.Context) error {
	p.closed.Add(1)
	return p.closeErr
}

func (p *observedProcess) Kill(context.Context) error {
	p.killed.Add(1)
	if p.killStarted != nil {
		close(p.killStarted)
	}
	return p.killErr
}

func (p *observedProcess) Detach() {}

func commandFor(p *observedProcess) *public.Command {
	p.id = public.NewExecutionID()
	return public.NewCommand(executorFunc(func(context.Context, public.CommandSpec) (public.Process, error) { return p, nil }), "program")
}

func TestCommandReportsOutputLossWithoutKillingTheProcess(t *testing.T) {
	for _, tc := range []struct {
		name       string
		report     error
		lost       int64
		incomplete bool
		want       error
	}{
		{"offline", public.ErrWorkspaceOffline, 0, false, public.ErrWorkspaceOffline},
		{"missing output", public.ErrOutputLost, 0, false, public.ErrOutputLost},
		{"unknown", public.ErrOutcomeUnknown, 0, false, public.ErrOutcomeUnknown},
		{"gap", nil, 3, false, public.ErrOutputLost},
		{"state reports missing output", nil, 0, true, public.ErrOutputLost},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := &observedProcess{state: &public.ProcessState{TerminationReason: "exited", OutputIncomplete: tc.incomplete}}
			p.stream = func(yield func(public.Output, error) bool) {
				if !yield(public.Output{Data: []byte("kept"), Segments: segment(4), Lost: tc.lost}, nil) {
					return
				}
				if tc.report != nil {
					yield(public.Output{}, tc.report)
				}
			}
			cmd := commandFor(p)
			data, err := cmd.Output(t.Context())
			if !errors.Is(err, tc.want) || string(data) != "kept" || p.killed.Load() != 0 || p.premature.Load() || p.waiting.Load() != 1 || cmd.State != p.state {
				t.Fatalf("output=%q err=%v kills=%d early wait=%v waits=%d state=%v", data, err, p.killed.Load(), p.premature.Load(), p.waiting.Load(), cmd.State)
			}
		})
	}
}

func TestCommandMustDrainOutputBeforeWaiting(t *testing.T) {
	t.Parallel()
	p := &observedProcess{state: &public.ProcessState{TerminationReason: "exited"}}
	ready := make(chan struct{})
	resume := make(chan struct{})
	p.stream = func(yield func(public.Output, error) bool) {
		close(ready)
		<-resume
		if p.waiting.Load() == 0 {
			yield(public.Output{Data: []byte("tail"), Segments: segment(4), Offset: 0}, nil)
		}
	}
	cmd := commandFor(p)
	var output bytes.Buffer
	cmd.Stdout = &output
	ctx, cancel := context.WithCancel(t.Context())
	if err := cmd.Start(ctx); err != nil {
		cancel()
		t.Fatal(err)
	}
	cancel()
	<-ready
	if err := cmd.Wait(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled wait: %v", err)
	}
	close(resume)
	if err := cmd.Wait(t.Context()); err != nil || p.premature.Load() || p.killed.Load() != 0 || output.String() != "tail" {
		t.Fatalf("output=%q early=%v err=%v", output.String(), p.premature.Load(), err)
	}
}

func TestCommandSpawnPassesScriptSpec(t *testing.T) {
	t.Parallel()
	id := public.NewExecutionID()
	p := &observedProcess{id: id}
	cmd := public.NewCommand(executorFunc(func(_ context.Context, spec public.CommandSpec) (public.Process, error) {
		if spec.DisplayName != "Check" || spec.Timeout != 15*time.Second || spec.Script != "run -v" {
			t.Fatalf("unexpected spec: %+v", spec)
		}
		return p, nil
	}), "run -v")
	cmd.Timeout, cmd.DisplayName = 15*time.Second, "Check"
	got, err := cmd.Spawn(t.Context())
	if err != nil || got != p || got.ExecutionID() != id || cmd.Process != p || p.drained.Load() || p.waiting.Load() != 0 {
		t.Fatalf("unexpected spawn: %v", err)
	}
	if err = cmd.Start(t.Context()); err == nil {
		t.Fatal("reran a spawned command")
	}
}

func TestCommandInvalidConfigurationNeverStarts(t *testing.T) {
	t.Parallel()
	for _, field := range []string{"stdin", "stdout", "empty script", "timeout"} {
		cmd := public.NewCommand(executorFunc(func(context.Context, public.CommandSpec) (public.Process, error) {
			t.Fatal("unexpected start")
			return nil, public.ErrStartFailed
		}), "run")
		switch field {
		case "stdin":
			cmd.Stdin = strings.NewReader("x")
		case "stdout":
			cmd.Stdout = io.Discard
		case "empty script":
			cmd.Script = "   "
		case "timeout":
			cmd.Timeout = -1
		}
		if _, err := cmd.Spawn(t.Context()); err == nil {
			t.Fatalf("accepted %s", field)
		}
	}
}

func TestCommandRunCancelsOrStopsAfterLocalWriterFailure(t *testing.T) {
	for _, reason := range []string{"cancel", "writer"} {
		t.Run(reason, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cmd := child(t, "block")
			want := context.Canceled
			if reason == "writer" {
				want = io.ErrShortWrite
			}
			cmd.Stdout = writerFunc(func(b []byte) (int, error) {
				if reason == "writer" {
					return 0, nil
				}
				cancel()
				return len(b), nil
			})
			if err := cmd.Run(ctx); !errors.Is(err, want) {
				t.Fatalf("error = %v, want %v", err, want)
			}
			p, ok := cmd.Process.(*localProcess)
			if !ok {
				t.Fatal("missing child process")
			}
			select {
			case <-p.done:
			case <-time.After(3 * time.Second):
				t.Fatal("child did not stop")
			}
		})
	}
}

func TestCommandUnknownInputNeverKillsOrRetries(t *testing.T) {
	t.Parallel()
	p := &observedProcess{inputStarted: make(chan struct{}), inputErr: public.ErrOutcomeUnknown}
	release := make(chan struct{})
	defer close(release)
	p.stream = func(func(public.Output, error) bool) { <-release }
	cmd := commandFor(p)
	cmd.Stdin = strings.NewReader("one input")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := cmd.Run(ctx); !errors.Is(err, public.ErrOutcomeUnknown) || p.killed.Load() != 0 {
		t.Fatalf("unknown input: %v, kills %d", err, p.killed.Load())
	}
}

func TestCommandCannotReportSuccessWithoutAnOutcome(t *testing.T) {
	t.Parallel()
	p := &observedProcess{}
	if err := commandFor(p).Run(t.Context()); !errors.Is(err, public.ErrOutcomeUnknown) || p.killed.Load() != 0 {
		t.Fatalf("no exit status: %v", err)
	}
}

func TestCommandLostOutputCannotWaitForeverForRemoteExit(t *testing.T) {
	t.Parallel()
	p := &observedProcess{waitBlock: true}
	p.stream = func(yield func(public.Output, error) bool) { yield(public.Output{}, public.ErrWorkspaceOffline) }
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	err := commandFor(p).Run(ctx)
	if !errors.Is(err, public.ErrWorkspaceOffline) || !errors.Is(err, public.ErrOutcomeUnknown) || p.killed.Load() != 0 || p.waiting.Load() != 1 {
		t.Fatalf("offline wait: %v, killed=%d, waits=%d", err, p.killed.Load(), p.waiting.Load())
	}
}

func TestCommandDoesNotWaitForUnreadStdin(t *testing.T) {
	t.Parallel()
	in, release := io.Pipe()
	defer func() { _ = release.Close() }()
	cmd := child(t, "directory")
	cmd.Stdin = in
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	if err := cmd.Run(ctx); err != nil || !cmd.State.Success() {
		t.Fatalf("unread input: %v", err)
	}
}

func TestCommandDetectsSingleStreamGaps(t *testing.T) {
	t.Parallel()
	p := &observedProcess{state: &public.ProcessState{TerminationReason: "exited"}}
	p.stream = func(yield func(public.Output, error) bool) {
		if yield(public.Output{Data: []byte("prefix"), Segments: segment(6)}, nil) {
			yield(public.Output{Offset: 10, Data: []byte("tail"), Segments: segment(4)}, nil)
		}
	}
	out, err := commandFor(p).Output(t.Context())
	if !errors.Is(err, public.ErrOutputLost) || string(out) != "prefixtail" || p.killed.Load() != 0 {
		t.Fatalf("gap: %q, %v", out, err)
	}
}

func TestRunReturnsWriterOwnershipOnlyAfterLastWrite(t *testing.T) {
	t.Parallel()
	p := &observedProcess{killStarted: make(chan struct{})}
	p.stream = func(yield func(public.Output, error) bool) {
		if yield(public.Output{Data: []byte("before"), Segments: segment(6)}, nil) {
			yield(public.Output{Offset: 6, Data: []byte("after"), Segments: segment(5)}, nil)
		}
	}
	entered, release := make(chan struct{}), make(chan struct{})
	cmd := commandFor(p)
	var out bytes.Buffer
	cmd.Stdout = writerFunc(func(b []byte) (int, error) {
		if out.Len() == 0 {
			close(entered)
			<-release
		}
		return out.Write(b)
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- cmd.Run(ctx) }()
	<-entered
	cancel()
	<-p.killStarted
	select {
	case err := <-done:
		close(release)
		t.Fatalf("Run returned before Writer.Write finished: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	if err := <-done; !errors.Is(err, context.Canceled) || out.String() != "before" || p.killed.Load() != 1 {
		t.Fatalf("cancel: %v, data %q, kills %d", err, out.String(), p.killed.Load())
	}
}

func TestCanceledCommandReportsUnconfirmedStopWithoutOutput(t *testing.T) {
	for _, tc := range []struct {
		name    string
		killErr error
	}{
		{"unconfirmed", errors.Join(public.ErrOutcomeUnknown, io.ErrUnexpectedEOF)},
		{"timeout", context.DeadlineExceeded},
		{"accepted", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			p := &observedProcess{killErr: tc.killErr, stream: func(yield func(public.Output, error) bool) {
				yield(public.Output{Data: []byte("prefix"), Segments: segment(6)}, nil)
				cancel()
			}}
			cmd := commandFor(p)
			cmd.MaxCaptureBytes = 1
			out, err := cmd.Output(ctx)
			if !errors.Is(err, context.Canceled) || errors.Is(err, public.ErrOutcomeUnknown) != (tc.killErr != nil) || p.killed.Load() != 1 {
				t.Fatalf("cancellation: %v, kills %d", err, p.killed.Load())
			}
			if out != nil || cmd.State != nil || errors.Is(err, public.ErrOutputTruncated) || errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatal("canceled command disclosed cached output or diagnostics")
			}
		})
	}
}

func TestRunCancellationDuringInputRequestsExactlyOneKill(t *testing.T) {
	t.Parallel()
	for range 50 {
		p := &observedProcess{inputStarted: make(chan struct{}), sendUntilCanceled: true, waitBlock: true}
		cmd := commandFor(p)
		cmd.Stdin = strings.NewReader("input")
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- cmd.Run(ctx) }()
		<-p.inputStarted
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) || p.killed.Load() != 1 {
			t.Fatalf("cancel: %v, kills %d", err, p.killed.Load())
		}
	}
}

func TestCommandPreservesReadFailureAlongsideIncompleteExit(t *testing.T) {
	t.Parallel()
	p := &observedProcess{state: &public.ProcessState{TerminationReason: "exited", OutputIncomplete: true}}
	p.stream = func(yield func(public.Output, error) bool) { yield(public.Output{}, public.ErrWorkspaceOffline) }
	err := commandFor(p).Run(t.Context())
	if !errors.Is(err, public.ErrWorkspaceOffline) || !errors.Is(err, public.ErrOutputLost) || p.killed.Load() != 0 {
		t.Fatalf("combined failure: %v", err)
	}
}

func TestCommandDirectSpawnDeliversInput(t *testing.T) {
	t.Parallel()
	cmd := child(t, "copy")
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	p, err := cmd.Spawn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	local, ok := p.(*localProcess)
	if !ok || local.in == nil {
		t.Fatal("Spawn did not open writable input")
	}
	if err = p.SendInput(ctx, []byte("available")); err != nil {
		t.Fatal(err)
	}
	_ = local.in.Close()
	var out bytes.Buffer
	for data, readErr := range p.Output(ctx) {
		if readErr != nil {
			t.Fatal(readErr)
		}
		out.Write(data.Data)
	}
	state, err := p.Wait(ctx)
	if err != nil || !state.Success() || out.String() != "available" {
		t.Fatalf("actual input=%q state=%v err=%v", out.String(), state, err)
	}
}

func TestRejectedCommandIOConsumesAttempt(t *testing.T) {
	for _, entry := range []string{"spawn", "output"} {
		t.Run(entry, func(t *testing.T) {
			var calls int
			cmd := public.NewCommand(executorFunc(func(context.Context, public.CommandSpec) (public.Process, error) {
				calls++
				return nil, public.ErrStartFailed
			}), "once")
			cmd.Stdout = io.Discard
			var err error
			switch entry {
			case "spawn":
				_, err = cmd.Spawn(t.Context())
			case "output":
				_, err = cmd.Output(t.Context())
			}
			if err == nil {
				t.Fatal("invalid I/O accepted")
			}
			cmd.Stdout = nil
			if err = cmd.Run(t.Context()); err == nil || calls != 0 {
				t.Fatalf("rejected command reached executor %d times: %v", calls, err)
			}
		})
	}
}

func TestCommandSeparatesStreamsAndClosesInput(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		tty   bool
		input io.Reader
		want  int32
	}{
		{"no input", false, nil, 1},
		{"input ends", false, strings.NewReader("data"), 1},
		{"PTY without input", true, nil, 0},
		{"PTY input ends", true, strings.NewReader("data"), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &observedProcess{id: public.NewExecutionID(), state: &public.ProcessState{TerminationReason: "exited"}, inputStarted: make(chan struct{})}
			first, second := public.StreamStdout, public.StreamStderr
			if tc.tty {
				first, second = public.StreamTerminal, public.StreamTerminal
			}
			p.stream = func(yield func(public.Output, error) bool) {
				if tc.input != nil {
					<-p.inputStarted
				}
				for p.closed.Load() != tc.want {
					time.Sleep(time.Millisecond)
				}
				yield(public.Output{Data: []byte("outerr"), Segments: []public.OutputSegment{{Stream: first, Length: 3}, {Stream: second, Length: 3}}}, nil)
			}
			cmd := public.NewCommand(executorFunc(func(_ context.Context, spec public.CommandSpec) (public.Process, error) {
				if spec.TTY != tc.tty {
					t.Errorf("TTY = %t", spec.TTY)
				}
				return p, nil
			}), "program")
			var stdout, stderr bytes.Buffer
			cmd.TTY, cmd.Stdin, cmd.Stdout = tc.tty, tc.input, &stdout
			wantOut, wantErr := "outerr", ""
			if !tc.tty {
				cmd.Stderr, wantOut, wantErr = &stderr, "out", "err"
			}
			if err := cmd.Run(t.Context()); err != nil || stdout.String() != wantOut || stderr.String() != wantErr || p.closed.Load() != tc.want {
				t.Fatalf("run = %v, stdout %q, stderr %q, closes %d", err, stdout.String(), stderr.String(), p.closed.Load())
			}
		})
	}
}

func TestCommandRejectsSeparateStderrOnPTYBeforeStarting(t *testing.T) {
	t.Parallel()
	cmd := public.NewCommand(executorFunc(func(context.Context, public.CommandSpec) (public.Process, error) {
		t.Error("started a command whose output cannot be separated")
		return nil, public.ErrStartFailed
	}), "program")
	cmd.TTY, cmd.Stderr = true, io.Discard
	if err := cmd.Run(t.Context()); err == nil {
		t.Fatal("accepted separate stderr on a PTY")
	}
}
