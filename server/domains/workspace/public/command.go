package public

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

const (
	commandCleanupTimeout = 2 * time.Second
	commandStderrLimit    = 8 << 10
)

// ErrOutputTruncated means a caller-selected capture limit dropped bytes.
// It does not imply that the target lost output or that the command failed.
var ErrOutputTruncated = errors.New("workspace: captured output truncated")

// Command describes one execution. Configure it before starting and do not
// copy it or change its fields while it runs. A failed start consumes it too.
type Command struct {
	// Args includes the executable as its first element. No shell is implied.
	Args []string
	// Dir requests a working directory in the workspace.
	Dir string
	// Env supplies environment variables for this command.
	Env map[string]string
	// Timeout is a process limit requested from the executor.
	Timeout time.Duration
	// Terminal selects a PTY. The zero size requests ordinary pipes.
	Terminal TerminalSize
	// Stdin supplies input. A reader blocked in Read must be released by its owner.
	Stdin io.Reader
	// Stdout receives stdout or the merged PTY stream. Nil discards it.
	// Writers must eventually return from Write, even after cancellation.
	Stdout io.Writer
	// Stderr receives the separate stderr stream when available.
	Stderr io.Writer
	// MaxCaptureBytes limits the prefix returned by Output or CombinedOutput.
	// Zero collects all bytes. Excess bytes are drained, not treated as a write failure.
	MaxCaptureBytes int64
	// Process is set on a successful start, including a direct Spawn.
	Process Process
	// State is set by Wait or Run when the exit status is available.
	State *ProcessState

	executor Executor
	started  atomic.Bool
	done     chan struct{}
	result   commandResult
}

// ExitError exposes the final state of an unsuccessful command.
type ExitError struct {
	*ProcessState
	// Stderr is the last 8 KiB of diagnostics captured by Output when Stderr was nil.
	Stderr []byte
}

// Remote executors must recheck the caller before releasing a cached result.
// This does not attach a second reader or poll the process again.
type commandResultAuthorizer interface {
	AuthorizeCommandResult(context.Context) error
}

type commandResult struct {
	state           *ProcessState
	err             error
	stopUnconfirmed bool
}

type commandIO struct {
	writing        sync.Mutex
	stdin          io.Reader
	stdout, stderr io.Writer
	pty            bool
}

type streamResult struct {
	err   error
	local bool
}

type stderrTail []byte

type captureBuffer struct {
	data      bytes.Buffer
	limit     int64
	truncated bool
}

func (b *captureBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if b.limit > 0 && int64(n) > b.limit-int64(b.data.Len()) {
		p = p[:b.limit-int64(b.data.Len())]
		b.truncated = true
	}
	_, _ = b.data.Write(p)
	return n, nil
}

func (b *captureBuffer) result(err error) ([]byte, error) {
	if b.truncated {
		err = errors.Join(err, ErrOutputTruncated)
	}
	return b.data.Bytes(), err
}

// Error describes the termination without including the command or its output.
func (e *ExitError) Error() string {
	if e.Signal != "" {
		return "workspace: process terminated by signal " + e.Signal
	}
	return fmt.Sprintf("workspace: process %s with exit code %d", e.TerminationReason, e.ExitCode)
}

// NewCommand prepares an execution without contacting the workspace.
func NewCommand(exec Executor, name string, args ...string) *Command {
	return &Command{executor: exec, Args: append([]string{name}, args...)}
}

// Spawn returns the process directly. The caller owns output, input and
// waiting. Pipe processes have writable input until CloseStdin. A PTY
// uses terminal input instead. Do not supply Stdin, Stdout or Stderr here.
func (c *Command) Spawn(ctx context.Context) (Process, error) {
	if err := c.claim(); err != nil {
		return nil, err
	}
	if c.Stdin != nil || c.Stdout != nil || c.Stderr != nil {
		return nil, errors.New("workspace: Spawn cannot use command I/O")
	}
	return c.spawn(ctx, true)
}

// Run starts the command and waits for its exit and output. Cancellation
// requests termination with an independent, bounded cleanup deadline.
func (c *Command) Run(ctx context.Context) error {
	if err := c.claim(); err != nil {
		return err
	}
	if err := c.startAndWait(ctx, c.Stdout, c.Stderr); err != nil {
		return err
	}
	return c.result.err
}

// Output collects stdout or PTY bytes. Diagnostics still go to Stderr if set.
func (c *Command) Output(ctx context.Context) ([]byte, error) {
	if err := c.claim(); err != nil {
		return nil, err
	}
	if c.Stdout != nil {
		return nil, errors.New("workspace: stdout already configured")
	}
	out := captureBuffer{limit: c.MaxCaptureBytes}
	var tail stderrTail
	stderr := c.Stderr
	if stderr == nil {
		stderr = &tail
	}
	if err := c.startAndWait(ctx, &out, stderr); err != nil {
		return nil, err
	}
	err := c.result.err
	if exit, ok := errors.AsType[*ExitError](err); ok && c.Stderr == nil {
		exit.Stderr = tail
	}
	return out.result(err)
}

// CombinedOutput collects the streams in the order delivered by the executor.
func (c *Command) CombinedOutput(ctx context.Context) ([]byte, error) {
	if err := c.claim(); err != nil {
		return nil, err
	}
	if c.Stdout != nil || c.Stderr != nil {
		return nil, errors.New("workspace: output already configured")
	}
	out := captureBuffer{limit: c.MaxCaptureBytes}
	if err := c.startAndWait(ctx, &out, &out); err != nil {
		return nil, err
	}
	return out.result(c.result.err)
}

// Start begins command I/O and returns. Its context limits only startup.
// Call Wait to collect the final state and any I/O failure.
func (c *Command) Start(ctx context.Context) error {
	if err := c.claim(); err != nil {
		return err
	}
	return c.start(ctx, context.WithoutCancel(ctx), c.Stdout, c.Stderr)
}

// Wait collects the outcome of Start. Canceling this wait leaves the process
// and command I/O running. The caller may wait again with another context.
func (c *Command) Wait(ctx context.Context) error {
	if c.done == nil {
		return errors.New("workspace: command was not started with Start")
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.done:
	}
	if err := c.deliverResult(ctx); err != nil {
		return err
	}
	return c.result.err
}

// A failed delivery must not expose captured bytes. An authorized caller
// still receives partial output when the command itself failed.
func (c *Command) deliverResult(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if gate, ok := c.executor.(commandResultAuthorizer); ok {
		if err := gate.AuthorizeCommandResult(ctx); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	c.State = c.result.state
	return nil
}

// Claim before validating any entry-specific options: even a failed attempt
// consumes the command. Wait is an observation, not a second attempt.
func (c *Command) claim() error {
	if !c.started.CompareAndSwap(false, true) {
		return errors.New("workspace: command already started")
	}
	return nil
}

func (c *Command) spawn(ctx context.Context, pipe bool) (Process, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.executor == nil || len(c.Args) == 0 || c.Args[0] == "" || c.Timeout < 0 || c.MaxCaptureBytes < 0 ||
		(c.Terminal != (TerminalSize{}) && (c.Terminal.Rows <= 0 || c.Terminal.Columns <= 0)) {
		return nil, fmt.Errorf("%w: invalid command specification", ErrStartFailed)
	}
	p, err := c.executor.Spawn(ctx, CommandSpec{Args: slices.Clone(c.Args), Dir: c.Dir, Env: maps.Clone(c.Env), Timeout: c.Timeout, Terminal: c.Terminal, Stdin: pipe && c.Terminal == (TerminalSize{})})
	if err != nil {
		return nil, err
	}
	if p == nil {
		return nil, ErrStartFailed
	}
	c.Process = p
	return p, nil
}

func (c *Command) startAndWait(ctx context.Context, stdout, stderr io.Writer) error {
	if err := c.start(ctx, ctx, stdout, stderr); err != nil {
		return err
	}
	// Finish cleanup and release the writers even on cancellation. Only the
	// delivery check below is subject to this additional time limit.
	<-c.done
	// Report an unconfirmed stop without disclosing the cached result or
	// attaching diagnostics from the remote process to a canceled call.
	if err := ctx.Err(); err != nil && c.result.stopUnconfirmed {
		return errors.Join(err, ErrOutcomeUnknown)
	}
	delivery, cancel := context.WithTimeout(ctx, commandCleanupTimeout)
	defer cancel()
	return c.deliverResult(delivery)
}

func (c *Command) start(ctx, lifetime context.Context, stdout, stderr io.Writer) error {
	p, err := c.spawn(ctx, c.Stdin != nil)
	if err != nil {
		return err
	}
	streams := commandIO{stdin: c.Stdin, stdout: stdout, stderr: stderr, pty: c.Terminal != (TerminalSize{})}
	c.done = make(chan struct{})
	go func() {
		defer close(c.done)
		c.result = streams.follow(lifetime, p)
		// Only the command owns this reader. Release it on every abandoned
		// observation, after any bounded kill attempt. Keep the reference.
		if c.result.state == nil {
			p.Detach()
		}
	}()
	return nil
}

// Some executors let Wait discard unread output. Finish the only output
// iterator first, including any tail emitted after the process has exited.
func (s *commandIO) follow(ctx context.Context, p Process) commandResult {
	work, stop := context.WithCancel(ctx)
	// The iterator might be blocked in a remote read when cancellation or
	// an input failure ends this run. Wait only for an active local Write.
	defer func() {
		stop()
		s.writing.Lock()
		s.stdout, s.stderr = nil, nil
		s.writing.Unlock()
	}()
	input, output := make(chan streamResult, 1), make(chan streamResult, 1)
	if s.stdin != nil {
		go func() { input <- s.copyInput(work, p) }()
	}
	go func() { output <- s.copyOutput(work, p) }()
	exit := make(chan commandResult, 1)
	var outputErr error
	var timeout <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return stopCommand(ctx, p, ctx.Err())
		case in := <-input:
			if in.err != nil {
				stop()
				return in.failure(ctx, p, outputErr)
			}
		case out := <-output:
			if out.local || ctx.Err() != nil {
				return out.failure(ctx, p, nil)
			}
			outputErr = out.err
			// A broken stream can leave a live process behind. Keep its
			// handle and give the executor a bounded chance to report exit.
			if outputErr != nil {
				timeout = time.After(commandCleanupTimeout)
			}
			go func() { state, err := p.Wait(work); exit <- commandResult{state: state, err: err} }()
		case <-timeout:
			return streamResult{err: ErrOutcomeUnknown}.failure(ctx, p, outputErr)
		case result := <-exit:
			if ctx.Err() != nil {
				return stopCommand(ctx, p, ctx.Err())
			}
			// Preserve an input failure already reported before exit. Never
			// wait for a reader that the child has no interest in consuming.
			select {
			case in := <-input:
				result.err = errors.Join(result.err, in.err)
			default:
			}
			return result.withOutput(outputErr)
		}
	}
}

func (r streamResult) failure(ctx context.Context, p Process, prior error) commandResult {
	if ctx.Err() != nil {
		return stopCommand(ctx, p, errors.Join(ctx.Err(), prior, r.err))
	}
	err := errors.Join(prior, r.err)
	if r.local {
		return stopCommand(ctx, p, err)
	}
	return commandResult{err: err}
}

func (r commandResult) withOutput(outputErr error) commandResult {
	if r.state == nil && r.err == nil {
		r.err = ErrOutcomeUnknown
	}
	if r.state != nil {
		if r.state.OutputIncomplete {
			outputErr = errors.Join(outputErr, ErrOutputLost)
		}
		if !r.state.Success() {
			r.err = errors.Join(r.err, &ExitError{ProcessState: r.state})
		}
	}
	r.err = errors.Join(r.err, outputErr)
	return r
}

func stopCommand(ctx context.Context, p Process, cause error) commandResult {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), commandCleanupTimeout)
	defer cancel()
	killed := make(chan error, 1)
	go func() { killed <- p.Kill(cleanup) }()
	select {
	case err := <-killed:
		return commandResult{err: errors.Join(cause, err), stopUnconfirmed: err != nil}
	case <-cleanup.Done():
		return commandResult{err: errors.Join(cause, ErrOutcomeUnknown), stopUnconfirmed: true}
	}
}

func (s *commandIO) copyOutput(ctx context.Context, p Process) streamResult {
	var gap error
	offsets := Offsets{}
	for chunk, err := range p.Output(ctx) {
		if ctx.Err() != nil {
			return streamResult{err: ctx.Err()}
		}
		if err != nil {
			return streamResult{err: errors.Join(gap, err)}
		}
		if chunk.Lost != 0 {
			gap = ErrOutputLost
		}
		if chunk.Stream != StreamTerminal {
			if chunk.Offset != offsets[chunk.Stream] {
				gap = ErrOutputLost
			}
			offsets[chunk.Stream] = chunk.Offset + int64(len(chunk.Data))
		}
		if result := s.write(ctx, chunk); result.err != nil {
			return result
		}
	}
	return streamResult{err: gap}
}

func (s *commandIO) write(ctx context.Context, chunk Output) streamResult {
	s.writing.Lock()
	defer s.writing.Unlock()
	if ctx.Err() != nil {
		return streamResult{err: ctx.Err()}
	}
	var dst io.Writer
	switch chunk.Stream {
	case StreamStdout, StreamTerminal:
		dst = s.stdout
	case StreamStderr:
		dst = s.stderr
	default:
		return streamResult{err: ErrOutputLost}
	}
	if dst == nil || len(chunk.Data) == 0 {
		return streamResult{}
	}
	n, err := dst.Write(chunk.Data)
	if err == nil && n != len(chunk.Data) {
		err = io.ErrShortWrite
	}
	return streamResult{err: err, local: err != nil}
}

func (s *commandIO) copyInput(ctx context.Context, p Process) streamResult {
	buf := make([]byte, 32<<10)
	for {
		n, err := s.stdin.Read(buf)
		if ctx.Err() != nil {
			return streamResult{err: ctx.Err()}
		}
		if n > 0 {
			if sendErr := p.SendInput(ctx, buf[:n]); sendErr != nil {
				return streamResult{err: sendErr}
			}
		}
		if errors.Is(err, io.EOF) {
			if s.pty {
				return streamResult{}
			}
			return streamResult{err: p.CloseStdin(ctx)}
		}
		if err != nil {
			return streamResult{err: err, local: true}
		}
	}
}

func (t *stderrTail) Write(data []byte) (int, error) {
	n := len(data)
	if n >= commandStderrLimit {
		data = data[n-commandStderrLimit:]
		*t = (*t)[:0]
	}
	if drop := len(*t) + len(data) - commandStderrLimit; drop > 0 {
		*t = (*t)[drop:]
	}
	*t = append(*t, data...)
	return n, nil
}
