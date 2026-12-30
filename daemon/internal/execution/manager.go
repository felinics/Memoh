// Package execution supervises in-memory executions for one daemon boot. Each
// runs a single script, either with separate standard streams or in a PTY. Output
// and deduplication records live strictly in memory.
package execution

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"syscall"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/daemon/internal/proc"
	"github.com/felinics/memoh/v2/daemon/internal/upstream"
)

// Execution bounds and retention limits.
const (
	// MaxLiveExecutions caps concurrent active terminals so every live ID fits
	// inside a single Hello or Heartbeat without truncation.
	MaxLiveExecutions = upstream.MaxLiveExecutions
	// MaxFinishedOutputBytes caps combined retained output across finished
	// terminals in exact decimal bytes (64,000,000 B).
	MaxFinishedOutputBytes int64 = 64_000_000
	// MaxFinishedExecutions caps the number of retained finished terminals.
	MaxFinishedExecutions = 4096
	// FinishedRetention expires finished terminal output 6 hours after
	// its output finishes draining.
	FinishedRetention = 6 * time.Hour

	maxIDLength       = 128
	maxSeenExecutions = 1 << 16
	drainWaitLimit    = time.Second
)

// Spawn outcomes.
const (
	SpawnStarted SpawnStatus = iota + 1
	SpawnStartFailed
	SpawnFinal
)

var (
	errManagerClosed   = errors.New("execution: manager is closed")
	errReleaseDeadline = errors.New("execution: deadline elapsed during release")
	errTooManyLive     = errors.New("execution: live execution limit reached")
	errSeenCapacity    = errors.New("execution: boot execution history limit reached")
	// ErrUnknownExecution reports that the requested execution is unknown or evicted.
	ErrUnknownExecution = errors.New("execution: unknown execution")
	// ErrInvalidID reports an execution ID containing disallowed characters.
	ErrInvalidID = errors.New("execution: invalid execution ID")
)

// Process is the Manager's view of a held or running process.
type Process interface {
	Identity() proc.Identity
	Release() error
	// PTY is nil unless the spec requested a terminal.
	PTY() *proc.PTY
	// Stdin is the writable input pipe, or nil for a PTY.
	Stdin() *os.File
	Kill() error
	Done() <-chan struct{}
	Wait() error
	ExitStatus() proc.ExitStatus
}

// StartFunc creates a held process for spec.
type StartFunc func(ctx context.Context, spec proc.Spec) (Process, error)

// Request describes one script execution to launch.
type Request struct {
	InvalidDirectory bool
	ExecutionID      string
	StartSeq         int64
	Script           string
	// TTY selects a fixed 24x80 PTY instead of separate standard streams.
	TTY            bool
	Interpreter    string
	Env            []string
	Overrides      []string
	Dir            string
	ToolCredential []byte
	ServerURL      string
	Identity       upstream.Identity
	Timeout        time.Duration
}

// SpawnStatus is the outcome of Spawn.
type SpawnStatus int

// SpawnResult is the outcome of Spawn.
type SpawnResult struct {
	Status       SpawnStatus
	StartFailure *upstream.StartFailure
}

// Observer receives one-shot lifecycle notifications from a Manager.
// Callbacks run on Manager goroutines and must not call back into Manager.
type Observer struct {
	FinalEvent func(upstream.Event)
	Error      func(executionID string, err error)
}

type spawnRecord struct {
	status       SpawnStatus
	startFailure *upstream.StartFailure
}

type finishedEntry struct {
	id         string
	ring       *outputRing
	bytes      int64
	finishedAt time.Time
}

type trackedExecution struct {
	id         string
	p          Process
	ring       *outputRing
	releaseErr error
	released   chan struct{}
	ended      chan struct{}
	// writing and inputClosed are guarded by Manager.mu.
	writing     bool
	inputClosed bool

	mu    sync.Mutex
	cause upstream.ResultKind
}

type executionLock struct {
	mu   sync.Mutex
	refs int
}

// Manager supervises in-memory terminals for a single daemon boot.
type Manager struct {
	start StartFunc
	now   func() time.Time

	work sync.WaitGroup

	mu            sync.Mutex
	obs           Observer
	closed        bool
	closing       chan struct{}
	starting      int // Reserved slots not yet transferred to running.
	running       map[string]*trackedExecution
	seen          map[string]spawnRecord
	finished      []finishedEntry
	finishedByID  map[string]int
	finishedBytes int64
	writes        map[string]map[uuid.UUID]WriteStatus
	writeCount    int
	locks         map[string]*executionLock
}

// NewManager returns an in-memory Manager backed by start.
func NewManager(start StartFunc) *Manager {
	if start == nil {
		start = StartProcess
	}
	return &Manager{
		start:        start,
		now:          time.Now,
		closing:      make(chan struct{}),
		running:      make(map[string]*trackedExecution),
		seen:         make(map[string]spawnRecord),
		finishedByID: make(map[string]int),
		writes:       make(map[string]map[uuid.UUID]WriteStatus),
		locks:        make(map[string]*executionLock),
	}
}

// StartProcess creates a held process with proc.Start.
func StartProcess(ctx context.Context, spec proc.Spec) (Process, error) {
	return proc.Start(ctx, spec)
}

// ValidateID checks that id contains only lowercase ASCII letters, digits,
// underscores, and hyphens.
func ValidateID(id string) error {
	if id == "" || len(id) > maxIDLength {
		return fmt.Errorf("%w: %q", ErrInvalidID, id)
	}
	for _, c := range id {
		ok := c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-'
		if !ok {
			return fmt.Errorf("%w: %q", ErrInvalidID, id)
		}
	}
	return nil
}

// SetObserver installs callbacks before spawning terminals.
func (m *Manager) SetObserver(obs Observer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.obs = obs
}

// Close stops accepting new terminals, terminates all active terminals, and
// waits for supervisors and tail drains to finish.
func (m *Manager) Close(_ context.Context) {
	m.mu.Lock()
	if !m.closed {
		m.closed = true
		close(m.closing)
	}
	m.mu.Unlock()
	m.work.Wait()
}

// Spawn starts a terminal at most once per execution ID within this daemon boot.
func (m *Manager) Spawn(ctx context.Context, req Request) (SpawnResult, error) {
	if err := ValidateID(req.ExecutionID); err != nil {
		return SpawnResult{}, err
	}
	if req.Timeout < 0 {
		return SpawnResult{}, errors.New("execution: negative execution timeout")
	}
	defer m.lock(req.ExecutionID)()

	if prior, ok, err := m.reserveSpawn(req.ExecutionID); err != nil || ok {
		return prior, err
	}
	defer m.work.Done()
	return m.startReserved(ctx, req)
}

// Kill fences executionID within this boot and terminates it if running.
// Without a running execution, only an ID bound to this boot emits a canceled
// FinalEvent once.
func (m *Manager) Kill(ctx context.Context, executionID string, boundToThisRun bool) error {
	if err := ValidateID(executionID); err != nil {
		return err
	}
	if !m.beginKillWork(executionID) {
		return nil
	}
	defer m.work.Done()
	defer m.lock(executionID)()

	t, emitCanceled := m.lookupOrFenceKill(executionID, boundToThisRun)
	if t == nil {
		if emitCanceled {
			m.emitFinal(executionID, upstream.Result{Kind: upstream.ResultCanceled})
		}
		return nil
	}
	t.revokeTool()
	if !t.claim(upstream.ResultKill) {
		<-t.ended
		return nil
	}
	return m.finish(ctx, t)
}

// Live returns all tracked active execution IDs ordered lexicographically.
func (m *Manager) Live() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	ids := make([]string, 0, len(m.running))
	for id := range m.running {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// LiveConfirmed returns execution IDs confirmed released and still alive on
// this boot, ordered lexicographically. The result never exceeds MaxLiveExecutions.
func (m *Manager) LiveConfirmed() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var ids []string
	for id, t := range m.running {
		select {
		case <-t.released:
		default:
			continue
		}
		if t.releaseErr != nil {
			continue
		}
		t.mu.Lock()
		ending := t.cause != ""
		t.mu.Unlock()
		if ending {
			continue
		}
		select {
		case <-t.p.Done():
			continue
		default:
		}
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// ReadOutput reads up to limit bytes of output starting at offset.
func (m *Manager) ReadOutput(executionID string, offset int64, limit int) (OutputRange, error) {
	if err := ValidateID(executionID); err != nil {
		return OutputRange{}, err
	}
	m.mu.Lock()
	m.evictFinishedLocked(m.now())
	var ring *outputRing
	if t := m.running[executionID]; t != nil {
		ring = t.ring
	} else if idx, ok := m.finishedByID[executionID]; ok {
		ring = m.finished[idx].ring
	}
	m.mu.Unlock()
	if ring == nil {
		return OutputRange{}, ErrUnknownExecution
	}
	return ring.read(offset, limit)
}

// SweepFinished drops finished terminal outputs whose retention expired.
func (m *Manager) SweepFinished() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.evictFinishedLocked(m.now())
}

func (m *Manager) reserveSpawn(id string) (SpawnResult, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return SpawnResult{}, false, errManagerClosed
	}
	if rec, ok := m.seen[id]; ok {
		return SpawnResult{Status: rec.status, StartFailure: cloneStartFailure(rec.startFailure)}, true, nil
	}
	if m.starting+len(m.running) >= MaxLiveExecutions {
		return SpawnResult{}, false, errTooManyLive
	}
	if len(m.seen) >= maxSeenExecutions {
		return SpawnResult{}, false, errSeenCapacity
	}
	m.seen[id] = spawnRecord{status: SpawnFinal}
	m.starting++
	m.work.Add(1)
	return SpawnResult{}, false, nil
}

func (m *Manager) startReserved(ctx context.Context, req Request) (SpawnResult, error) {
	if req.InvalidDirectory {
		failure := &proc.StartError{Reason: proc.ReasonWorkDirNotFound, Err: os.ErrInvalid}
		m.finishStartFailure(req.ExecutionID, failure)
		return SpawnResult{Status: SpawnStartFailed, StartFailure: failureOf(failure)}, nil
	}
	spec, err := proc.ScriptSpecWithInterpreter(req.Script, req.Interpreter, req.TTY, req.Env, req.Overrides, req.Dir)
	if err != nil {
		failure := asStartError(err)
		m.finishStartFailure(req.ExecutionID, failure)
		return SpawnResult{Status: SpawnStartFailed, StartFailure: failureOf(failure)}, nil
	}
	ring := newOutputRing()
	var pipes outputPipes
	if !req.TTY {
		pipes, err = newOutputPipes()
		if err != nil {
			failure := asStartError(err)
			m.finishStartFailure(req.ExecutionID, failure)
			return SpawnResult{Status: SpawnStartFailed, StartFailure: failureOf(failure)}, nil
		}
		spec.Stdout, spec.Stderr = pipes.stdoutW, pipes.stderrW
	}
	p, err := m.startHeld(ctx, req, spec)
	// Only the child keeps the write ends, so its exit ends the output.
	pipes.closeWriters()
	if err != nil {
		pipes.closeReaders()
		failure := asStartError(err)
		m.finishStartFailure(req.ExecutionID, failure)
		return SpawnResult{Status: SpawnStartFailed, StartFailure: failureOf(failure)}, nil
	}
	ring.startDrain(outputFeeds(p, pipes))
	t := m.track(context.WithoutCancel(ctx), req, p, ring)
	if t == nil {
		return m.abortBeforeTrack(req.ExecutionID, p, ring)
	}
	return m.release(ctx, t)
}

func (m *Manager) abortBeforeTrack(id string, p Process, ring *outputRing) (SpawnResult, error) {
	killErr := abandon(p)
	_, _ = ring.awaitDrain(drainWaitLimit)
	m.finishStartFailure(id, &proc.StartError{Reason: proc.ReasonOther, Err: errManagerClosed})
	return SpawnResult{}, errors.Join(errManagerClosed, killErr)
}

func (m *Manager) beginKillWork(executionID string) bool {
	m.mu.Lock()
	if m.closed {
		t := m.running[executionID]
		m.mu.Unlock()
		if t != nil {
			t.revokeTool()
			<-t.ended
		}
		return false
	}
	m.work.Add(1)
	m.mu.Unlock()
	return true
}

func (m *Manager) lookupOrFenceKill(executionID string, boundToThisRun bool) (*trackedExecution, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := m.running[executionID]
	_, seen := m.seen[executionID]
	if t == nil && !seen && boundToThisRun && len(m.seen) < maxSeenExecutions {
		m.seen[executionID] = spawnRecord{status: SpawnFinal}
		return nil, true
	}
	return t, false
}

func (m *Manager) release(ctx context.Context, t *trackedExecution) (SpawnResult, error) {
	var err error
	if ctx.Err() != nil {
		err = &proc.StartError{Reason: proc.ReasonPermissionDenied, Err: ctx.Err()}
	} else {
		err = t.p.Release()
	}
	t.releaseErr = err
	close(t.released)
	if err != nil {
		t.revokeTool()
		if t.claim(upstream.ResultDied) {
			_ = m.finish(ctx, t)
		}
	}
	t.mu.Lock()
	timedOut := t.cause == upstream.ResultTimeout
	t.mu.Unlock()
	if err == nil && !timedOut {
		m.mu.Lock()
		m.seen[t.id] = spawnRecord{status: SpawnStarted}
		m.mu.Unlock()
		return SpawnResult{Status: SpawnStarted}, nil
	}
	<-t.ended
	if rejected, ok := errors.AsType[*proc.StartError](err); ok {
		return SpawnResult{Status: SpawnStartFailed, StartFailure: failureOf(rejected)}, nil
	}
	if timedOut {
		return SpawnResult{}, errors.Join(errReleaseDeadline, err)
	}
	return SpawnResult{}, err
}

func (m *Manager) track(ctx context.Context, req Request, p Process, ring *outputRing) *trackedExecution {
	t := &trackedExecution{
		id:       req.ExecutionID,
		p:        p,
		ring:     ring,
		released: make(chan struct{}),
		ended:    make(chan struct{}),
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil
	}
	m.starting--
	m.running[req.ExecutionID] = t
	m.work.Add(1)
	var timer *time.Timer
	if req.Timeout > 0 {
		timer = time.NewTimer(req.Timeout)
	}
	go m.watch(ctx, t, timer)
	return t
}

func (m *Manager) watch(ctx context.Context, t *trackedExecution, timer *time.Timer) {
	defer m.work.Done()
	var deadline <-chan time.Time
	if timer != nil {
		defer timer.Stop()
		deadline = timer.C
	}
	reason := upstream.ResultKill
	select {
	case <-t.p.Done():
		reason = upstream.ResultExit
	case <-deadline:
		reason = upstream.ResultTimeout
	case <-m.closing:
		t.revokeTool()
	}
	if t.claim(reason) {
		if err := m.finish(ctx, t); err != nil {
			m.reportError(t.id, err)
		}
	} else {
		<-t.ended
	}
}

func (m *Manager) finish(_ context.Context, t *trackedExecution) error {
	defer close(t.ended)
	t.revokeTool()
	killErr := stopWriters(t.p)
	_ = t.p.Wait()
	<-t.released

	total, incomplete := t.ring.awaitDrain(drainWaitLimit)

	if rejected, ok := errors.AsType[*proc.StartError](t.releaseErr); ok {
		m.mu.Lock()
		delete(m.running, t.id)
		m.seen[t.id] = spawnRecord{status: SpawnStartFailed, startFailure: failureOf(rejected)}
		m.mu.Unlock()
		m.emitFinal(t.id, upstream.Result{Kind: upstream.ResultStartFailed, StartFailure: failureOf(rejected)})
		return killErr
	}

	res := m.exitResult(t, total, incomplete)
	finishedAt := m.now()
	m.mu.Lock()
	delete(m.running, t.id)
	m.appendFinishedLocked(finishedEntry{
		id:         t.id,
		ring:       t.ring,
		bytes:      t.ring.retainedBytes(),
		finishedAt: finishedAt,
	}, finishedAt)
	m.mu.Unlock()
	m.emitFinal(t.id, res)
	if killErr != nil {
		return fmt.Errorf("execution: terminate process group of %s: %w", t.id, killErr)
	}
	return nil
}

func (m *Manager) exitResult(t *trackedExecution, total int64, incomplete bool) upstream.Result {
	res := upstream.Result{Kind: t.cause}
	if t.releaseErr != nil && res.Kind != upstream.ResultTimeout {
		res.Kind = upstream.ResultDied
		incomplete = true
	}
	if res.Kind == upstream.ResultExit {
		status := t.p.ExitStatus()
		res.ExitCode = status.Code
		res.Signal = status.Signal
	}
	res.Output = &upstream.OutputEnd{Stdout: total, Incomplete: incomplete}
	return res
}

func (m *Manager) finishStartFailure(id string, startErr *proc.StartError) {
	failure := failureOf(startErr)
	m.mu.Lock()
	m.starting--
	m.seen[id] = spawnRecord{status: SpawnStartFailed, startFailure: failure}
	m.mu.Unlock()
	m.emitFinal(id, upstream.Result{Kind: upstream.ResultStartFailed, StartFailure: failure})
}

func (m *Manager) appendFinishedLocked(entry finishedEntry, now time.Time) {
	m.evictFinishedLocked(now)
	m.finished = append(m.finished, entry)
	m.finishedBytes += entry.bytes
	m.finishedByID[entry.id] = len(m.finished) - 1
	m.trimFinishedLocked()
}

func (m *Manager) evictFinishedLocked(now time.Time) {
	cutoff := now.Add(-FinishedRetention)
	drop := 0
	for drop < len(m.finished) && !m.finished[drop].finishedAt.After(cutoff) {
		m.finishedBytes -= m.finished[drop].bytes
		delete(m.finishedByID, m.finished[drop].id)
		drop++
	}
	if drop > 0 {
		m.compactFinishedLocked(drop)
	}
}

func (m *Manager) trimFinishedLocked() {
	drop := 0
	for len(m.finished)-drop > MaxFinishedExecutions || m.finishedBytes > MaxFinishedOutputBytes {
		m.finishedBytes -= m.finished[drop].bytes
		delete(m.finishedByID, m.finished[drop].id)
		drop++
	}
	if drop > 0 {
		m.compactFinishedLocked(drop)
	}
}

func (m *Manager) compactFinishedLocked(drop int) {
	copy(m.finished, m.finished[drop:])
	clear(m.finished[len(m.finished)-drop:])
	m.finished = m.finished[:len(m.finished)-drop]
	for i := range m.finished {
		m.finishedByID[m.finished[i].id] = i
	}
}

func stopWriters(p Process) error {
	if group, ok := p.(interface{ KillGroup() error }); ok {
		return group.KillGroup()
	}
	return p.Kill()
}

func abandon(p Process) error {
	killErr := p.Kill()
	_ = p.Wait()
	return killErr
}

func (m *Manager) lock(id string) func() {
	m.mu.Lock()
	l := m.locks[id]
	if l == nil {
		l = &executionLock{}
		m.locks[id] = l
	}
	l.refs++
	m.mu.Unlock()
	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		m.mu.Lock()
		l.refs--
		if l.refs == 0 {
			delete(m.locks, id)
		}
		m.mu.Unlock()
	}
}

func (m *Manager) emitFinal(id string, res upstream.Result) {
	m.mu.Lock()
	f := m.obs.FinalEvent
	m.mu.Unlock()
	if f == nil {
		return
	}
	f(upstream.Event{
		ID:          "evt_" + rand.Text(),
		ExecutionID: id,
		Result:      res,
	})
}

func (m *Manager) reportError(id string, err error) {
	m.mu.Lock()
	f := m.obs.Error
	m.mu.Unlock()
	if f != nil {
		f(id, err)
	}
}

func (t *trackedExecution) claim(reason upstream.ResultKind) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.cause != "" {
		return false
	}
	select {
	case <-t.p.Done():
		reason = upstream.ResultExit
	default:
	}
	t.cause = reason
	return true
}

func cloneStartFailure(f *upstream.StartFailure) *upstream.StartFailure {
	if f == nil {
		return nil
	}
	cp := *f
	return &cp
}

func asStartError(err error) *proc.StartError {
	if startErr, ok := errors.AsType[*proc.StartError](err); ok {
		return startErr
	}
	return &proc.StartError{Reason: proc.ReasonOther, Err: err}
}

func failureOf(startErr *proc.StartError) *upstream.StartFailure {
	reason := upstream.FailureOther
	switch startErr.Reason {
	case proc.ReasonProgramNotFound:
		reason = upstream.FailureProgramNotFound
	case proc.ReasonPermissionDenied:
		reason = upstream.FailurePermissionDenied
	case proc.ReasonWorkDirNotFound:
		reason = upstream.FailureWorkDirNotFound
	case proc.ReasonOther:
	}
	var message string
	if errno, ok := errors.AsType[syscall.Errno](startErr); ok && errno != 0 {
		message = errno.Error()
	} else if errors.Is(startErr, proc.ErrStartTimeout) {
		message = proc.ErrStartTimeout.Error()
	} else if startErr.Err != nil {
		message = startErr.Err.Error()
	}
	return &upstream.StartFailure{Reason: reason, Message: message}
}
