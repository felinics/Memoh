package public

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const commandCleanupTimeout = 2 * time.Second

// ErrOutputTruncated means a caller-selected capture limit dropped bytes.
// It does not imply that the target lost output or that the command failed.
var ErrOutputTruncated = errors.New("workspace: captured output truncated")

// Command describes one command execution. Configure it before starting and
// do not copy it or change its fields while it runs. A failed start consumes it too.
type Command struct {
	// DisplayName is an optional public label in execution projections. Do not
	// include secrets. Use at most 120 Unicode code points and no controls
	// or line separators. Surrounding whitespace is trimmed.
	DisplayName string
	// Script is the script text passed to the executor.
	Script string
	// TTY runs the command inside a PTY with merged output. See CommandSpec.TTY.
	TTY bool
	// Interpreter optionally selects a builtin executor or registered workspace custom script.
	Interpreter string
	// Dir requests a working directory in the workspace.
	Dir string
	// Env supplies environment variables for this command.
	Env map[string]string
	// Timeout is a process limit requested from the executor.
	Timeout time.Duration
	// Stdin supplies input. A reader blocked in Read must be released by its owner.
	// Without a PTY, the command reads end of file after the reader ends, or at
	// once when Stdin is nil.
	Stdin io.Reader
	// Stdout receives standard output, or all output of a PTY. Nil discards it.
	// Writers must eventually return from Write, even after cancellation.
	Stdout io.Writer
	// Stderr receives standard error. Nil discards it. A PTY has no separate
	// error stream and does not accept this writer.
	Stderr io.Writer
	// MaxCaptureBytes limits the prefix returned by Output.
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
	writing sync.Mutex
	stdin   io.Reader
	stdout  io.Writer
	stderr  io.Writer
	tty     bool
}

type streamResult struct {
	err   error
	local bool
}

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

// Error describes the termination without including the script or its output.
func (e *ExitError) Error() string {
	if e.Signal != "" {
		return "workspace: process terminated by signal " + e.Signal
	}
	return fmt.Sprintf("workspace: process %s with exit code %d", e.TerminationReason, e.ExitCode)
}

// NewCommand prepares a command without contacting the workspace.
func NewCommand(exec Executor, script string) *Command {
	return &Command{executor: exec, Script: script}
}

// Spawn returns the process directly. The caller owns output, input and
// waiting. Do not supply Stdin, Stdout or Stderr here.
func (c *Command) Spawn(ctx context.Context) (Process, error) {
	if err := c.claim(); err != nil {
		return nil, err
	}
	if c.Stdin != nil || c.Stdout != nil || c.Stderr != nil {
		return nil, errors.New("workspace: Spawn cannot use command I/O")
	}
	return c.spawn(ctx)
}

// Run starts the command and waits for its exit and output. Cancellation
// requests termination with an independent, bounded cleanup deadline.
func (c *Command) Run(ctx context.Context) error {
	if err := c.claim(); err != nil {
		return err
	}
	if err := c.startAndWait(ctx, c.Stdout); err != nil {
		return err
	}
	return c.result.err
}

// Output collects standard output, or all output of a PTY.
func (c *Command) Output(ctx context.Context) ([]byte, error) {
	if err := c.claim(); err != nil {
		return nil, err
	}
	if c.Stdout != nil {
		return nil, errors.New("workspace: stdout already configured")
	}
	out := captureBuffer{limit: c.MaxCaptureBytes}
	if err := c.startAndWait(ctx, &out); err != nil {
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
	return c.start(ctx, context.WithoutCancel(ctx), c.Stdout)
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

func (c *Command) spawn(ctx context.Context) (Process, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.executor == nil || strings.TrimSpace(c.Script) == "" || c.Timeout < 0 || c.MaxCaptureBytes < 0 || (c.TTY && c.Stderr != nil) {
		return nil, fmt.Errorf("%w: invalid command specification", ErrStartFailed)
	}
	p, err := c.executor.Spawn(ctx, CommandSpec{
		DisplayName: c.DisplayName,
		Script:      c.Script,
		Interpreter: c.Interpreter,
		TTY:         c.TTY,
		Dir:         c.Dir,
		Env:         maps.Clone(c.Env),
		Timeout:     c.Timeout,
	})
	if err != nil {
		return nil, err
	}
	if p == nil {
		return nil, ErrStartFailed
	}
	if p.ExecutionID().IsZero() {
		// The command may already have started, but there is no attempt to follow.
		p.Detach()
		return nil, ErrOutcomeUnknown
	}
	c.Process = p
	return p, nil
}

func (c *Command) startAndWait(ctx context.Context, stdout io.Writer) error {
	if err := c.start(ctx, ctx, stdout); err != nil {
		return err
	}
	// Finish cleanup and release the writer even on cancellation. Only the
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

func (c *Command) start(ctx, lifetime context.Context, stdout io.Writer) error {
	p, err := c.spawn(ctx)
	if err != nil {
		return err
	}
	streams := commandIO{stdin: c.Stdin, stdout: stdout, stderr: c.Stderr, tty: c.TTY}
	c.done = make(chan struct{})
	go func() {
		defer close(c.done)
		c.result = streams.follow(lifetime, p)
		// Only the command owns this reader. Release it on every abandoned
		// observation, after any bounded kill attempt. Keep the execution ID.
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
	defer func() {
		stop()
		s.writing.Lock()
		s.stdout, s.stderr = nil, nil
		s.writing.Unlock()
	}()
	input, output := make(chan streamResult, 1), make(chan streamResult, 1)
	go func() { input <- s.copyInput(work, p) }()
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
	var offset int64
	for chunk, err := range p.Output(ctx) {
		if ctx.Err() != nil {
			return streamResult{err: ctx.Err()}
		}
		if err != nil {
			return streamResult{err: errors.Join(gap, err)}
		}
		if chunk.Lost != 0 || chunk.Offset != offset {
			gap = ErrOutputLost
		}
		offset = chunk.Offset + int64(len(chunk.Data))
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
	if !ValidSegments(chunk.Segments, len(chunk.Data)) {
		return streamResult{err: ErrOutputLost}
	}
	data := chunk.Data
	for _, segment := range chunk.Segments {
		part := data[:segment.Length]
		data = data[segment.Length:]
		target := s.stdout
		if segment.Stream == StreamStderr {
			target = s.stderr
		}
		if target == nil {
			continue
		}
		n, err := target.Write(part)
		if err == nil && n != len(part) {
			err = io.ErrShortWrite
		}
		if err != nil {
			return streamResult{err: err, local: true}
		}
	}
	return streamResult{}
}

func (s *commandIO) copyInput(ctx context.Context, p Process) streamResult {
	if s.stdin == nil {
		if !s.tty {
			// Nothing had to be delivered. The process outcome stands on its own.
			_ = p.CloseInput(ctx)
		}
		return streamResult{}
	}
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
			return s.closeInput(ctx, p)
		}
		if err != nil {
			return streamResult{err: err, local: true}
		}
	}
}

// A command that ended or closed its input first needs no end of file.
func (s *commandIO) closeInput(ctx context.Context, p Process) streamResult {
	if s.tty {
		return streamResult{}
	}
	if err := p.CloseInput(ctx); err != nil && !errors.Is(err, io.ErrClosedPipe) {
		return streamResult{err: err}
	}
	return streamResult{}
}
