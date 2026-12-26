// Package terminal runs terminals on the local machine and keeps their local
// state: the record of each terminal ahead of its process, the output files
// of non-interactive commands, results, tombstones, and the final events
// that report results to the server.
package terminal

import (
	"context"
	"crypto/rand"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"syscall"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/store"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream"
)

// Spawn outcomes.
const (
	// SpawnStarted means the command has started, now or earlier in this
	// daemon run.
	SpawnStarted SpawnStatus = iota + 1
	// SpawnStartFailed means the shell or program did not start; the user
	// command did not run.
	SpawnStartFailed
	// SpawnFinal means the terminal was killed or reported final; nothing
	// was started.
	SpawnFinal
)

// maxIDLength bounds terminal IDs, which name output directories.
const maxIDLength = 128

var (
	errManagerClosed   = errors.New("terminal: manager is closed")
	errReleaseDeadline = errors.New("terminal: execution deadline elapsed during release")
	// ErrUnknownTerminal reports that the Manager has no output for the
	// requested terminal.
	ErrUnknownTerminal = errors.New("terminal: unknown terminal")
	// ErrInvalidID reports a terminal ID that is not a plain name: only
	// lowercase ASCII letters, digits, '_', and '-' are allowed, so that
	// two IDs never name the same file on a case-insensitive file system.
	ErrInvalidID = errors.New("terminal: invalid terminal ID")
	// ErrInvalidChannel reports an unknown output channel or offset.
	ErrInvalidChannel = errors.New("terminal: invalid output channel or offset")
)

// Process is a terminal process as seen by the Manager; *proc.Process
// implements it.
type Process interface {
	Identity() proc.Identity
	Release() error
	PTY() *proc.PTY
	Stdin() *os.File
	Kill() error
	Done() <-chan struct{}
	Wait() error
	ExitStatus() proc.ExitStatus
}

// StartFunc creates a held process for spec.
type StartFunc func(ctx context.Context, spec proc.Spec) (Process, error)

// Request asks the Manager to start one terminal.
type Request struct {
	// InvalidDirectory is a target-side resolution failure before process creation.
	InvalidDirectory bool
	TerminalID       string
	StartSeq         int64
	Spec             proc.Spec
	// Timeout is measured from release, even if the caller detaches or disconnects.
	Timeout time.Duration
	// NoViewerTimeout is a live viewer policy, not an execution deadline.
	// During this daemon run, end an interactive process after this long without
	// any attached viewer, starting at release or when the last viewer leaves.
	// Non-positive values disable it. Commands without a PTY ignore it.
	NoViewerTimeout time.Duration
}

// SpawnStatus is the outcome of Spawn.
type SpawnStatus int

// SpawnResult is the outcome of Spawn.
type SpawnResult struct {
	Status SpawnStatus
	// StartFailure says why the command did not start (SpawnStartFailed).
	StartFailure *upstream.StartFailure
}

// Observer receives notifications from a Manager. Nil fields are skipped.
// The functions run on Manager goroutines and must not call back into the
// Manager.
type Observer struct {
	// Started reports a released non-interactive command whose output is
	// growing.
	Started func(terminalID string)
	// Ended reports that a terminal has a result and its output is final.
	Ended func(terminalID string)
	// EventQueued reports that a final event was queued.
	EventQueued func()
	// Error reports a failure that has no caller to return to.
	Error func(terminalID string, err error)
}

// Manager runs terminals and keeps their local state. Call Recover before
// starting terminals.
type Manager struct {
	store     *store.Store
	start     StartFunc
	outputDir string
	budget    *outputBudget
	retain    bool
	// viewerLease applies to terminals started afterwards; mu guards it.
	viewerLease time.Duration

	// Count starts, supervisors and result writes before Close can observe them.
	work sync.WaitGroup

	mu      sync.Mutex
	obs     Observer
	closed  bool
	closing chan struct{}
	running map[string]*term
	// Keep a bounded tail of finished PTYs for readers racing process exit.
	recentFeeds [16]finishedFeed
	nextFeed    int
	// writes holds the outcome of every write of this run by terminal and
	// write ID. It outlives the process, because a repeated write must not be
	// reported as not applied.
	writes     map[string]map[uuid.UUID]WriteStatus
	writeCount int
	locks      map[string]*termLock
}

// term owns the process from just before release until durable settlement.
type term struct {
	id      string
	p       Process
	capture *capture
	// viewers sets the size of an interactive terminal; nil for a command.
	viewers *viewers
	feed    *ViewerFeed
	// The supervisor may stop a process while Release is still in flight.
	// Only settlement needs its evidence. Each channel publishes the error
	// immediately above it, without taking the manager lock.
	releaseErr error
	released   chan struct{}
	finishErr  error
	ended      chan struct{}
	// Manager.mu guards writes in progress and the input close.
	writing     bool
	stdinClosed bool

	mu    sync.Mutex
	cause upstream.ResultKind
}

// recordedResult keeps the input mode only in the local terminal record.
// The final event sent upstream contains the unmodified result.
type recordedResult struct {
	upstream.Result
	Stdin bool `json:"stdin,omitzero"`
}

// termLock serializes the commands for one terminal.
type termLock struct {
	mu   sync.Mutex
	refs int
}

// NewManager returns a Manager that records terminals in st, creates
// processes with start, and keeps command output under outputDir.
func NewManager(st *store.Store, start StartFunc, outputDir string) *Manager {
	return &Manager{
		store:       st,
		start:       start,
		outputDir:   outputDir,
		viewerLease: defaultViewerLease,
		running:     make(map[string]*term),
		closing:     make(chan struct{}),
		writes:      make(map[string]map[uuid.UUID]WriteStatus),
		locks:       make(map[string]*termLock),
	}
}

// StartProcess creates a held process with proc.Start.
func StartProcess(ctx context.Context, spec proc.Spec) (Process, error) {
	p, err := proc.Start(ctx, spec)
	if err != nil {
		return nil, err
	}
	return p, nil
}

// ValidateID reports ErrInvalidID unless id is a plain name that can be used
// as a file name on every platform.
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

// SetObserver sets the functions notified of terminal changes. Call it before
// Recover.
func (m *Manager) SetObserver(obs Observer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.obs = obs
}

// Close terminates commands that require a live timer or piped capture. Other processes retain the usual restart recovery behavior.
func (m *Manager) Close(_ context.Context) {
	m.mu.Lock()
	if !m.closed {
		m.closed = true
		close(m.closing)
	}
	m.mu.Unlock()
	m.work.Wait()
}

// Spawn starts a terminal unless this daemon run already knows it: a
// terminal with a tombstone is final, and a terminal with a record has
// started or failed to start before. The caller checks the start sequence.
func (m *Manager) Spawn(ctx context.Context, req Request) (SpawnResult, error) {
	return m.spawn(ctx, req, nil)
}

// SpawnWithFeed applies Spawn's durable deduplication before starting the
// sole reader of an interactive terminal. A retry keeps the original feed.
func (m *Manager) SpawnWithFeed(ctx context.Context, req Request) (SpawnResult, error) {
	if req.Spec.TTY == nil {
		return SpawnResult{}, ErrNotInteractive
	}
	return m.spawn(ctx, req, &ViewerFeed{})
}

// Start runs a terminal that has no record yet, committing each step before
// the next: write the record (terminal ID and start sequence), create the
// held process and write its identity, write the release mark, and release
// the process. If the daemon stops between steps, the record tells the next
// run what may be left behind.
//
// If the shell or program does not start, Start ends the record with a
// start_failed result, queues its final event, and returns an error that
// carries the *proc.StartError.
func (m *Manager) Start(ctx context.Context, req Request) (Process, error) {
	return m.startRequest(ctx, req, nil)
}

// Kill handles a kill request or a final notice for a terminal: it records a
// tombstone, so that the terminal is never started afterwards, and
// terminates the process if it runs. A terminal without a record gets the
// result canceled if it is bound to this daemon run, which then never started
// it. One bound to an earlier run gets no result here: that run may have
// started it on a state directory this run does not have.
func (m *Manager) Kill(ctx context.Context, terminalID string, boundToThisRun bool) error {
	if !m.beginWork() {
		return errManagerClosed
	}
	defer m.work.Done()
	defer m.lock(terminalID)()

	m.mu.Lock()
	t := m.running[terminalID]
	m.mu.Unlock()
	var canceled *store.Event
	if t == nil && boundToThisRun {
		var err error
		if canceled, err = m.canceledEvent(ctx, terminalID); err != nil {
			return err
		}
	}
	added, err := m.store.AddTombstone(ctx, terminalID, canceled)
	if t == nil {
		if err == nil && added && canceled != nil {
			m.notifyQueued()
		}
		return err
	}
	// A storage failure must not keep a known process running on revocation.
	// Its existing launch record still prevents a second start.
	if !t.claim(upstream.ResultKill) {
		// Another termination path is already recording the result.
		<-t.ended
		return err
	}
	return errors.Join(err, m.finish(ctx, t))
}

// Recover handles the records left by the previous daemon run, before the
// daemon connects to the server:
//   - A record without the release mark is discarded with its output: the
//     process never ran the user command and exited with the previous run.
//   - A released record without a result gets one. If a live process still
//     has both the recorded PID and start time, it is terminated and the
//     result is kill; otherwise the command ended while the daemon was down
//     and the result is died. In both cases the output is marked possibly
//     incomplete and its final offsets are the current file lengths.
//
// Every terminal that has a result keeps a tombstone, and its record is
// removed.
func (m *Manager) Recover(ctx context.Context) error {
	records, err := m.store.List(ctx)
	if err != nil {
		return fmt.Errorf("terminal: recover: %w", err)
	}
	var errs []error
	for _, rec := range records {
		if err := m.recoverRecord(ctx, rec); err != nil {
			errs = append(errs, fmt.Errorf("terminal: recover %s: %w", rec.TerminalID, err))
		}
	}
	return errors.Join(errs...)
}

// Live returns executions without a durable result, including exits whose
// final transaction has not committed yet, ordered by ID.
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

// ReadOutput reads at most limit bytes of a terminal's output channel from
// offset. Sealed reports that the terminal has a result, so the output no
// longer grows.
func (m *Manager) ReadOutput(_ context.Context, terminalID string, ch upstream.Channel, offset int64, limit int) ([]byte, bool, error) {
	if err := ValidateID(terminalID); err != nil {
		return nil, false, err
	}
	defer m.lock(terminalID)()
	// A terminal that no longer runs has final output files, so checking
	// before the read never reports sealed for a read that misses output.
	m.mu.Lock()
	_, running := m.running[terminalID]
	m.mu.Unlock()
	data, err := m.ReadOutputAt(terminalID, ch, offset, limit)
	if err != nil {
		return nil, false, err
	}
	return data, !running, nil
}

func (m *Manager) spawn(ctx context.Context, req Request, feed *ViewerFeed) (SpawnResult, error) {
	if err := ValidateID(req.TerminalID); err != nil {
		return SpawnResult{}, err
	}
	defer m.lock(req.TerminalID)()

	tomb, err := m.store.HasTombstone(ctx, req.TerminalID)
	if err != nil {
		return SpawnResult{}, err
	}
	if tomb {
		return SpawnResult{Status: SpawnFinal}, nil
	}
	rec, err := m.store.Get(ctx, req.TerminalID)
	switch {
	case err == nil:
		return existingSpawn(rec)
	case !errors.Is(err, store.ErrNotFound):
		return SpawnResult{}, err
	}
	_, startErr, err := m.startLocked(ctx, req, feed)
	if err != nil {
		return SpawnResult{}, err
	}
	if startErr != nil {
		return SpawnResult{Status: SpawnStartFailed, StartFailure: failureOf(startErr)}, nil
	}
	return SpawnResult{Status: SpawnStarted}, nil
}

func (m *Manager) startRequest(ctx context.Context, req Request, feed *ViewerFeed) (Process, error) {
	if err := ValidateID(req.TerminalID); err != nil {
		return nil, err
	}
	defer m.lock(req.TerminalID)()
	p, startErr, err := m.startLocked(ctx, req, feed)
	if err != nil {
		return nil, err
	}
	if startErr != nil {
		return nil, fmt.Errorf("terminal: start %s: %w", req.TerminalID, startErr)
	}
	return p, nil
}

// canceledEvent returns the final event of a terminal that has no record, or
// nil if it has one.
func (m *Manager) canceledEvent(ctx context.Context, terminalID string) (*store.Event, error) {
	_, err := m.store.Get(ctx, terminalID)
	if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	ev, err := newEvent(terminalID, upstream.Result{Kind: upstream.ResultCanceled})
	if err != nil {
		return nil, err
	}
	return &ev, nil
}

// startLocked implements Start for a caller that holds the terminal lock. A
// non-nil *proc.StartError means the command did not start and the result
// start_failed is recorded; err reports any other failure.
func (m *Manager) startLocked(ctx context.Context, req Request, feed *ViewerFeed) (Process, *proc.StartError, error) {
	id := req.TerminalID
	if req.Timeout < 0 {
		return nil, nil, errors.New("terminal: negative execution timeout")
	}
	if !m.beginWork() {
		return nil, nil, errManagerClosed
	}
	defer m.work.Done()
	if err := m.store.Insert(ctx, id, req.StartSeq); err != nil {
		return nil, nil, fmt.Errorf("terminal: record %s: %w", id, err)
	}
	if req.InvalidDirectory {
		failure := &proc.StartError{Reason: proc.ReasonWorkDirNotFound, Err: os.ErrInvalid}
		return nil, failure, m.recordStartFailure(ctx, id, failure)
	}
	var captured *capture
	if req.Spec.TTY == nil {
		var err error
		captured, err = m.captureOutput(ctx, id, &req.Spec)
		if err != nil {
			return nil, nil, errors.Join(err, m.store.Delete(ctx, id))
		}
	}
	p, startErr, err := m.prepare(ctx, req, feed)
	if startErr != nil || err != nil {
		captured.finish()
		return nil, startErr, err
	}
	life := context.WithoutCancel(ctx)
	t := m.track(life, req, p, feed, captured)
	if t == nil {
		err = m.abandon(life, id, p, errors.New("terminal: shutdown before release"))
		captured.finish()
		return nil, nil, err
	}
	return m.release(life, t)
}

// prepare commits the process identity and release mark before letting the
// process run. The child owns the only remaining writers after start.
func (m *Manager) prepare(ctx context.Context, req Request, feed *ViewerFeed) (Process, *proc.StartError, error) {
	id, spec := req.TerminalID, req.Spec
	p, err := m.start(ctx, spec)
	if spec.TTY == nil {
		_ = spec.Stdout.Close()
		_ = spec.Stderr.Close()
	}
	if err != nil {
		startErr := asStartError(err)
		return nil, startErr, m.recordStartFailure(ctx, id, startErr)
	}
	if feed != nil {
		feed.start(p.PTY(), *spec.TTY)
	}
	if err := m.store.SetIdentity(ctx, id, p.Identity()); err != nil {
		return nil, nil, m.abandon(ctx, id, p, err)
	}
	if err := m.store.MarkReleased(ctx, id); err != nil {
		return nil, nil, m.abandon(ctx, id, p, err)
	}
	return p, nil, nil
}

// The launcher alone can prove that the command never ran. A slow or
// missing reply must not delay termination or grant another timeout budget.
func (m *Manager) release(ctx context.Context, t *term) (Process, *proc.StartError, error) {
	err := t.p.Release()
	if err == nil && t.capture != nil {
		m.mu.Lock()
		started := m.obs.Started
		m.mu.Unlock()
		if started != nil {
			started(t.id)
		}
	}
	t.releaseErr = err
	close(t.released)
	if err != nil && t.claim(upstream.ResultDied) {
		_ = m.finish(ctx, t)
	}
	t.mu.Lock()
	timedOut := t.cause == upstream.ResultTimeout
	t.mu.Unlock()
	if err == nil && !timedOut {
		return t.p, nil, nil
	}
	<-t.ended
	if rejected, certain := errors.AsType[*proc.StartError](err); certain {
		return nil, rejected, t.finishErr
	}
	if timedOut {
		err = errors.Join(errReleaseDeadline, err)
	}
	return nil, nil, errors.Join(err, t.finishErr)
}

// Publish the process and arm one supervisor before opening the launch gate.
// Shutdown either refuses this held child or reaches that same supervisor.
func (m *Manager) track(ctx context.Context, req Request, p Process, feed *ViewerFeed, captured *capture) *term {
	id, tty := req.TerminalID, req.Spec.TTY
	t := &term{capture: captured, id: id, p: p, feed: feed, released: make(chan struct{}), ended: make(chan struct{})}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil
	}
	if tty != nil {
		resize := func(size proc.Size) error {
			if err := p.PTY().Resize(size); err != nil {
				return err
			}
			if feed != nil {
				feed.append(ViewerDelta{Size: size})
			}
			return nil
		}
		t.viewers = newViewers(*tty, m.viewerLease, resize, func(err error) { m.reportError(id, err) })
		if req.NoViewerTimeout > 0 {
			t.viewers.watchIdle(req.NoViewerTimeout)
		}
	}
	m.running[id] = t
	m.work.Add(1)
	var timer *time.Timer
	if req.Timeout > 0 {
		timer = time.NewTimer(req.Timeout)
	}
	go m.watch(ctx, t, timer)
	return t
}

// One watcher spans release, execution and shutdown. Never acquire the
// manager lock on the way to stopping a timed-out process group.
func (m *Manager) watch(ctx context.Context, t *term, timer *time.Timer) {
	defer m.work.Done()
	var deadline <-chan time.Time
	if timer != nil {
		defer timer.Stop()
		deadline = timer.C
	}
	var idle <-chan struct{}
	if t.viewers != nil {
		idle = t.viewers.idle
	}
	reason := upstream.ResultKill
	select {
	case <-t.p.Done():
		reason = upstream.ResultExit
	case <-deadline:
		reason = upstream.ResultTimeout
	case <-idle:
		// The viewer timer closed admission. No terminal lock is needed.
	case <-m.closing:
		if timer == nil && !t.capture.piped() {
			reason = t.shutdownCause(idle)
			if reason == "" {
				return
			}
		}
	}
	if t.claim(reason) {
		if err := m.finish(ctx, t); err != nil {
			m.reportError(t.id, err)
		}
	} else {
		<-t.ended
	}
}

// Shutdown cancels a pending viewer lease policy, not an idle decision
// that already won the viewer lock. Untimed sessions remain recoverable.
func (t *term) shutdownCause(idle <-chan struct{}) upstream.ResultKind {
	if t.viewers != nil {
		t.viewers.close()
	}
	select {
	case <-t.p.Done():
		return upstream.ResultExit
	case <-idle:
		return upstream.ResultKill
	default:
		if stdin := t.p.Stdin(); stdin != nil {
			_ = stdin.Close()
		}
		return ""
	}
}

// finish runs only for the winning claim. Stop the writers first, even if
// the launcher has not yet reported whether exec succeeded.
func (m *Manager) finish(ctx context.Context, t *term) (err error) {
	defer func() {
		t.finishErr = err
		close(t.ended)
	}()
	if t.viewers != nil {
		t.viewers.close()
	}
	// Background processes of the command may still write its output; the
	// output is final only once every process of the group is gone.
	killErr := t.stopWriters()
	_ = t.p.Wait()
	<-t.released
	if rejected, certain := errors.AsType[*proc.StartError](t.releaseErr); certain {
		t.capture.finish()
		// The held launcher can itself exit before delivering its report.
		// Its exit status is not the requested program's exit status.
		err = m.recordStartFailure(ctx, t.id, rejected)
		m.mu.Lock()
		delete(m.running, t.id)
		m.mu.Unlock()
		return errors.Join(killErr, err)
	}
	res := upstream.Result{Kind: t.cause}
	if t.releaseErr != nil && res.Kind != upstream.ResultTimeout {
		res.Kind = upstream.ResultDied
	}
	if res.Kind == upstream.ResultExit {
		status := t.p.ExitStatus()
		res = upstream.Result{Kind: upstream.ResultExit, ExitCode: status.Code, Signal: status.Signal}
	}
	if t.capture != nil {
		res.Output = m.outputEnd(t.id, t.capture.finish() || t.releaseErr != nil)
	}
	// A canceled kill request or daemon shutdown cannot undo the process exit.
	// Commit its result before removing the terminal from the live snapshot.
	err = m.persistExit(context.WithoutCancel(ctx), t, recordedResult{Result: res, Stdin: t.p.Stdin() != nil})
	if killErr != nil {
		killErr = fmt.Errorf("terminal: terminate process group of %s: %w", t.id, killErr)
	}
	return errors.Join(killErr, err)
}

func (m *Manager) untrack(t *term) {
	m.mu.Lock()
	delete(m.running, t.id)
	if t.feed != nil {
		m.recentFeeds[m.nextFeed] = finishedFeed{id: t.id, feed: t.feed}
		m.nextFeed = (m.nextFeed + 1) % len(m.recentFeeds)
	}
	obs := m.obs
	m.mu.Unlock()
	if obs.Ended != nil {
		obs.Ended(t.id)
	}
	m.notifyQueued()
}

func (m *Manager) recoverRecord(ctx context.Context, rec store.Record) error {
	id := rec.TerminalID
	switch {
	case rec.Ended:
		// The previous run recorded the result and queued its event.
	case !rec.Released || rec.Identity == nil:
		return errors.Join(m.store.Delete(ctx, id), m.removeOutput(id))
	default:
		matched, err := proc.Terminate(*rec.Identity)
		if err != nil {
			return err
		}
		res := upstream.Result{Kind: upstream.ResultDied, Output: m.outputEnd(id, true)}
		if matched {
			res.Kind = upstream.ResultKill
		}
		if err := m.recordResult(ctx, id, recordedResult{Result: res}); err != nil {
			return err
		}
		m.notifyQueued()
	}
	if _, err := m.store.AddTombstone(ctx, id, nil); err != nil {
		return err
	}
	return m.store.Delete(ctx, id)
}

// recordStartFailure ends a record with the result start_failed. If that
// fails, it removes the record so that a retried spawn starts afresh; the
// command did not run.
func (m *Manager) recordStartFailure(ctx context.Context, id string, startErr *proc.StartError) error {
	result := upstream.Result{Kind: upstream.ResultStartFailed, StartFailure: failureOf(startErr)}
	err := m.recordResult(ctx, id, recordedResult{Result: result})
	if err != nil {
		return errors.Join(err, m.store.Delete(ctx, id))
	}
	m.notifyQueued()
	return nil
}

// abandon kills a held process that was not released and removes its
// record; the command never ran.
func (m *Manager) abandon(ctx context.Context, id string, p Process, cause error) error {
	killErr := p.Kill()
	_ = p.Wait()
	return errors.Join(fmt.Errorf("terminal: start %s: %w", id, cause), killErr, m.store.Delete(ctx, id))
}

// lock serializes the commands for one terminal and returns the unlock
// function.
func (m *Manager) lock(id string) func() {
	m.mu.Lock()
	l := m.locks[id]
	if l == nil {
		l = &termLock{}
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

// beginWork admits an operation before shutdown and, if accepted,
// counts it until work.Done.
func (m *Manager) beginWork() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return false
	}
	m.work.Add(1)
	return true
}

func (m *Manager) notifyQueued() {
	m.mu.Lock()
	f := m.obs.EventQueued
	m.mu.Unlock()
	if f != nil {
		f()
	}
}

func (m *Manager) reportError(id string, err error) {
	m.mu.Lock()
	f := m.obs.Error
	m.mu.Unlock()
	if f != nil {
		f(id, err)
	}
}

// claim freezes the first observed cause. The OS may already have reported
// a natural exit even when the launch acknowledgement or watcher is late.
func (t *term) claim(reason upstream.ResultKind) bool {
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

// existingSpawn answers a spawn for a terminal that already has a record in
// this daemon run.
func existingSpawn(rec store.Record) (SpawnResult, error) {
	if !rec.Ended {
		return SpawnResult{Status: SpawnStarted}, nil
	}
	var res recordedResult
	if err := json.Unmarshal(rec.Result, &res); err != nil {
		return SpawnResult{}, fmt.Errorf("terminal: decode result of %s: %w", rec.TerminalID, err)
	}
	if res.Kind == upstream.ResultStartFailed {
		return SpawnResult{Status: SpawnStartFailed, StartFailure: res.StartFailure}, nil
	}
	return SpawnResult{Status: SpawnStarted}, nil
}

// newEvent builds the final event for a result.
func newEvent(id string, res upstream.Result) (store.Event, error) {
	ev := upstream.Event{ID: "evt_" + rand.Text(), TerminalID: id, Result: res}
	payload, err := json.Marshal(ev)
	if err != nil {
		return store.Event{}, fmt.Errorf("terminal: encode event of %s: %w", id, err)
	}
	return store.Event{EventID: ev.ID, TerminalID: id, Payload: payload}, nil
}

// asStartError returns the *proc.StartError in err, or wraps err as a start
// failure for another reason.
func asStartError(err error) *proc.StartError {
	if startErr, ok := errors.AsType[*proc.StartError](err); ok {
		return startErr
	}
	return &proc.StartError{Reason: proc.ReasonOther, Err: err}
}

// failureOf leaves out the error's own text, which can repeat the command's
// arguments and is stored and shown by the server.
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
	}
	return &upstream.StartFailure{Reason: reason, Message: message}
}
