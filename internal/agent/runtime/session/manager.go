package sessionruntime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	agentevent "github.com/felinics/memoh/internal/agent/event"
	"github.com/felinics/memoh/internal/agent/runtime/native"
	"github.com/felinics/memoh/internal/agent/runtime/session/ledger"
	"github.com/felinics/memoh/internal/agent/turn"
	chatview "github.com/felinics/memoh/internal/agent/view"
	"github.com/felinics/memoh/internal/errlog"
	"github.com/felinics/memoh/internal/errs"
	"github.com/felinics/memoh/internal/runtimefence"
)

type Manager struct {
	// tuning is embedded so every derived timing reads as m.ownerLeaseTTL,
	// m.reaperTick and so on, with one construction site deriving them all.
	tuning

	backend     Backend
	distributed DistributedBackend
	// liveness answers "is an owner still alive", which the ledger cannot. Both
	// backends provide it; only a distributed backend has leases to expire.
	liveness LivenessBackend
	// runs is required by production Admit. Backend-only tests may omit it
	// to exercise live reservations without a durable row.
	runs ledger.Store
	// fence is the persistence-ownership cutover applied with each claim. It is
	// required whenever runs is set: a claim that skipped it would leave a
	// superseded owner able to keep writing history.
	fence FenceActivator
	// cluster records the declared topology so admission can refuse to run
	// multi-instance without a shared backend instead of silently splitting.
	cluster bool
	// reaper is this instance's candidate janitor. Every instance runs one; at
	// most one of them holds leadership at a time.
	reaper         *Reaper
	ownerID        string
	stateTTL       time.Duration
	commandAckTTL  time.Duration
	commandWorkers int
	logger         *slog.Logger
	newEpoch       func() string
	newGeneration  func() string

	mu                      sync.Mutex
	controls                map[runControlKey]*runControl
	commandHandler          func(context.Context, Command) error
	decisionStore           DecisionStore
	terminalObserver        func(context.Context, TerminalRun)
	admissionObserver       func(botID, sessionID string)
	waitingDecisionObserver func(ctx context.Context, botID, sessionID string)
	decisionFinalizer       func(context.Context, RunHandle) error
	terminalReconciler      func(context.Context) error
	cancelLostRunDecisions  func(context.Context, string, string, string, int64, string) error
	historyResetHandler     HistoryResetHandler
	pendingCommands         map[string]map[*commandWaiter]struct{}
	inflightCommandTargets  map[string]struct{}
	commandExecutions       map[string]chan struct{}
	admittedCommands        map[string]struct{}
	localCommandResults     map[string]localCommandResult
	// localFinishHandoffs are memory-backend runs whose owner retry budget was
	// exhausted. Memory has no lease index, so the shared reaper loop retries
	// these durable conclusions without retaining one goroutine per run.
	localFinishHandoffs map[runControlKey]RunHandle

	commandCancel       context.CancelFunc
	commandDone         chan struct{}
	subscriptionsMu     sync.Mutex
	subscriptionsClosed bool
	subscriptionsWG     sync.WaitGroup
	closeCh             chan struct{}
	closeOnce           sync.Once
	shutdownOnce        sync.Once
	shutdownDone        chan struct{}
	shutdownErr         error
}

type commandWaiter struct {
	result      chan error
	payloadHash string
}

type localCommandResult struct {
	result    Command
	expiresAt time.Time
}

type runControl struct {
	botID             string
	sessionID         string
	runID             string
	ownerID           string
	turnID            string
	turnPosition      int64
	generation        string
	fencingToken      int64
	abortCh           chan<- struct{}
	cancel            context.CancelFunc
	admissionCancel   context.CancelFunc
	lifecycleCtx      context.Context
	lifecycleCancel   context.CancelFunc
	injectCh          chan<- turn.InjectMessage
	injectMu          sync.Mutex
	injectStopped     bool
	steerWake         chan struct{} // guarded by Manager.mu; never closed
	converter         *chatview.UIMessageStreamConverter
	output            runOutput
	leaseStop         func()
	leaseDone         chan struct{}
	leaseLifecycleMu  sync.Mutex
	leaseMu           sync.RWMutex
	leaseValidUntil   time.Time
	leaseChanged      chan struct{}
	ready             chan struct{}
	readyOnce         sync.Once
	decisionMu        sync.Mutex
	decisionReady     chan struct{}
	decisionReadyOnce sync.Once

	// Registered before a decision commits; drained when shutdown classifies waits.
	decisionContinuations atomic.Int64
	// stepMu guards the step cursor: the highest durable step index whose
	// step_end marker this run has consumed into the live projection. Queue
	// steer anchoring waits on it so the anchor never precedes output that the
	// model loop already produced but the event consumer has not applied yet.
	stepMu       sync.Mutex
	stepConsumed int
	stepChanged  chan struct{}
	// pendingDecisions maps open decisions to whether they wait inline.
	// decisionInline marks runtimes that block inside the same turn
	// instead of parking and re-entering through EventAgentStart.
	pendingDecisions       map[string]bool
	decisionInline         bool
	abortStateMu           sync.Mutex
	claimEstablished       bool
	admissionComplete      bool
	abortRequested         bool
	abortFinalizing        bool
	durableFinishRetryOnce sync.Once
	finishRetryOnce        sync.Once
	ownershipCancel        context.CancelCauseFunc
	ownershipOnce          sync.Once
	// ownershipLost records that ownership was revoked *with cause*, as opposed
	// to the ordinary teardown that also revokes. Only the former means this
	// process may no longer speak for the run, and the runner cannot tell the two
	// apart: both reach it as a cancelled context.
	ownershipLost atomic.Bool
}

type runControlKey struct {
	botID     string
	sessionID string
	runID     string
}

func scopedRunControlKey(botID, sessionID, runID string) runControlKey {
	return runControlKey{
		botID:     strings.TrimSpace(botID),
		sessionID: strings.TrimSpace(sessionID),
		runID:     strings.TrimSpace(runID),
	}
}

func (c *runControl) key() runControlKey {
	if c == nil {
		return runControlKey{}
	}
	return scopedRunControlKey(c.botID, c.sessionID, c.runID)
}

func (c *runControl) handle() RunHandle {
	if c == nil {
		return RunHandle{}
	}
	return RunHandle{
		BotID: c.botID, SessionID: c.sessionID, RunID: c.runID, OwnerID: c.ownerID,
		TurnID: c.turnID, TurnPosition: c.turnPosition,
		Generation: c.generation, FencingToken: c.fencingToken,
	}
}

func (c *runControl) beginDecisionWait(decisionID string, inline bool) {
	if c == nil {
		return
	}
	c.decisionMu.Lock()
	defer c.decisionMu.Unlock()
	if len(c.pendingDecisions) == 0 {
		// Recreate the continuation barrier only on the first open decision:
		// replacing the channel per pending would strand any goroutine
		// already waiting on the previous one.
		c.decisionReady = make(chan struct{})
		c.decisionReadyOnce = sync.Once{}
	}
	if c.pendingDecisions == nil {
		c.pendingDecisions = map[string]bool{}
	}
	c.pendingDecisions[decisionKey(decisionID)] = inline
}

// endDecisionWait records that one pending decision reached a terminal
// status while the stream is still live (the inline model); a later empty
// FinishRun must not mistake a run with no open decisions for a parked
// native stream. It reports whether any decisions remain open.
func (c *runControl) endDecisionWait(decisionID string) bool {
	if c == nil {
		return false
	}
	c.decisionMu.Lock()
	defer c.decisionMu.Unlock()
	delete(c.pendingDecisions, decisionKey(decisionID))
	return len(c.pendingDecisions) > 0
}

// clearDecisionWaits drops every open decision: the re-entering stream owns
// the run again and any decisions it still needs will be raised anew.
func (c *runControl) clearDecisionWaits() {
	if c == nil {
		return
	}
	c.decisionMu.Lock()
	defer c.decisionMu.Unlock()
	c.pendingDecisions = nil
}

// decisionWaitActive reports at least one decision still pending from this
// control's point of view — the precondition for parking the run when its
// stream ends without a terminal status.
func (c *runControl) decisionWaitActive() bool {
	if c == nil {
		return false
	}
	c.decisionMu.Lock()
	defer c.decisionMu.Unlock()
	return len(c.pendingDecisions) > 0
}

// Only a deferred runtime may return from its producer while retaining a run
// for user input. An inline runtime's return ends execution even when a late
// decision notification was lost; durable finalization reconciles those rows.
func (c *runControl) canParkForDecision() bool {
	if c == nil {
		return false
	}
	c.decisionMu.Lock()
	defer c.decisionMu.Unlock()
	if c.decisionInline {
		return false
	}
	for _, inline := range c.pendingDecisions {
		if !inline {
			return true
		}
	}
	return false
}

// decisionKey identifies one decision across its pending and terminal
// events. An event without any id collapses onto a shared key, degrading to
// the historical single-flag behavior instead of leaking set entries.
func decisionKey(decisionID string) string {
	if id := strings.TrimSpace(decisionID); id != "" {
		return id
	}
	return "~unidentified"
}

// markInlineDecisions declares that this run's runtime blocks inline on
// decisions, so a terminal decision status resumes the run. Without the
// declaration the run keeps the native park semantics: only the re-entering
// EventAgentStart resumes it.
func (c *runControl) markInlineDecisions() {
	if c == nil {
		return
	}
	c.decisionMu.Lock()
	defer c.decisionMu.Unlock()
	c.decisionInline = true
}

func (c *runControl) inlineDecision(decisionID string) bool {
	if c == nil {
		return false
	}
	c.decisionMu.Lock()
	defer c.decisionMu.Unlock()
	return c.decisionInline || c.pendingDecisions[decisionKey(decisionID)]
}

func (c *runControl) hasInlineDecision() bool {
	if c == nil {
		return false
	}
	c.decisionMu.Lock()
	defer c.decisionMu.Unlock()
	if c.decisionInline {
		return true
	}
	for _, inline := range c.pendingDecisions {
		if inline {
			return true
		}
	}
	return false
}

// markDecisionReady releases WaitDecisionContinuationReady: the parked
// stream's terminal persistence is done and the decision's continuation may
// write its tool result without racing the assistant tool-call write.
func (c *runControl) markDecisionReady() {
	if c == nil {
		return
	}
	c.decisionMu.Lock()
	defer c.decisionMu.Unlock()
	if c.decisionReady == nil {
		c.decisionReady = make(chan struct{})
	}
	c.decisionReadyOnce.Do(func() { close(c.decisionReady) })
}

func (c *runControl) decisionReadySignal() <-chan struct{} {
	if c == nil {
		return nil
	}
	c.decisionMu.Lock()
	defer c.decisionMu.Unlock()
	return c.decisionReady
}

// markStepConsumed records that the live projection now holds every part of
// durable step stepIndex. Waiters blocked in awaitStepConsumed are woken.
func (c *runControl) markStepConsumed(stepIndex int) {
	if c == nil {
		return
	}
	c.stepMu.Lock()
	defer c.stepMu.Unlock()
	if stepIndex+1 > c.stepConsumed {
		c.stepConsumed = stepIndex + 1
	}
	if c.stepChanged != nil {
		close(c.stepChanged)
		c.stepChanged = nil
	}
}

// awaitStepConsumed blocks until the projection has consumed step stepIndex,
// the context ends, or the run's lifecycle context ends. Callers only pass an
// index whose step_end marker the native loop has already emitted, so the wait
// is bounded by event consumption, not by model progress.
func (c *runControl) awaitStepConsumed(ctx context.Context, stepIndex int) error {
	if c == nil {
		return nil
	}
	for {
		c.stepMu.Lock()
		if c.stepConsumed > stepIndex {
			c.stepMu.Unlock()
			return nil
		}
		if c.stepChanged == nil {
			c.stepChanged = make(chan struct{})
		}
		changed := c.stepChanged
		c.stepMu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		case <-c.lifecycleCtx.Done():
			return ErrRunOwnershipLost
		}
	}
}

type Options struct {
	OwnerID       string
	StateTTL      time.Duration
	OwnerLeaseTTL time.Duration
	// BackendLossGrace comes from config because a Redis restart budget depends
	// on the deployment. Everything else below OwnerLeaseTTL is derived.
	BackendLossGrace time.Duration
	// Cluster mirrors session_runtime.cluster.
	Cluster bool
	// Ledger is the durable session run store.
	Ledger ledger.Store
	// Fence applies the persistence-ownership cutover for a claimed run. It is
	// required together with Ledger.
	Fence                  FenceActivator
	CommandAckTTL          time.Duration
	CommandWorkerLimit     int
	Logger                 *slog.Logger
	EpochGenerator         func() string
	RunGenerationGenerator func() string
	// durableFinishRetryBudget is a test hook. Production uses a one-minute
	// budget before lease expiry hands convergence to the reaper.
	durableFinishRetryBudget time.Duration
	// ScanBatchSize and MaxScanBatchesPerTick exist so tests can watch recovery
	// page rather than to be tuned in production; both default to package
	// constants.
	ScanBatchSize         int32
	MaxScanBatchesPerTick int
}

const (
	defaultCommandAckTTL        = 2 * time.Second
	defaultCommandWorkerLimit   = 32
	defaultCommandRejectBacklog = 256
)

func NewManager(backend Backend, opts Options) *Manager {
	ownerID := strings.TrimSpace(opts.OwnerID)
	if ownerID == "" {
		ownerID = uuid.NewString()
	}
	stateTTL := opts.StateTTL
	if stateTTL <= 0 {
		stateTTL = 24 * time.Hour
	}
	leaseTTL := opts.OwnerLeaseTTL
	if leaseTTL <= 0 {
		leaseTTL = 30 * time.Second
	}
	commandAckTTL := opts.CommandAckTTL
	if commandAckTTL <= 0 {
		commandAckTTL = defaultCommandAckTTL
	}
	commandWorkers := opts.CommandWorkerLimit
	if commandWorkers <= 0 {
		commandWorkers = defaultCommandWorkerLimit
	}
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	distributed, _ := backend.(DistributedBackend)
	liveness, _ := backend.(LivenessBackend)
	newEpoch := opts.EpochGenerator
	if newEpoch == nil {
		newEpoch = uuid.NewString
	}
	newGeneration := opts.RunGenerationGenerator
	if newGeneration == nil {
		newGeneration = uuid.NewString
	}
	tune := newTuning(leaseTTL, opts.BackendLossGrace, opts.ScanBatchSize, opts.MaxScanBatchesPerTick)
	if opts.durableFinishRetryBudget > 0 {
		tune.durableFinishRetryBudget = opts.durableFinishRetryBudget
	}
	return &Manager{
		tuning:                 tune,
		backend:                backend,
		distributed:            distributed,
		liveness:               liveness,
		runs:                   opts.Ledger,
		fence:                  opts.Fence,
		cluster:                opts.Cluster,
		ownerID:                ownerID,
		stateTTL:               stateTTL,
		commandAckTTL:          commandAckTTL,
		commandWorkers:         commandWorkers,
		logger:                 log.With(slog.String("component", "session_runtime")),
		newEpoch:               newEpoch,
		newGeneration:          newGeneration,
		controls:               make(map[runControlKey]*runControl),
		pendingCommands:        make(map[string]map[*commandWaiter]struct{}),
		inflightCommandTargets: make(map[string]struct{}),
		commandExecutions:      make(map[string]chan struct{}),
		admittedCommands:       make(map[string]struct{}),
		localCommandResults:    make(map[string]localCommandResult),
		localFinishHandoffs:    make(map[runControlKey]RunHandle),
		closeCh:                make(chan struct{}),
		shutdownDone:           make(chan struct{}),
	}
}

// IsDistributed reports whether this manager coordinates owners through a
// cross-process backend. Memory managers intentionally return false.
func (m *Manager) IsDistributed() bool {
	return m != nil && m.distributed != nil
}

func (m *Manager) isClosed() bool {
	if m == nil || m.closeCh == nil {
		return false
	}
	select {
	case <-m.closeCh:
		return true
	default:
		return false
	}
}

// SetCommandHandler installs the owner-local executor for routed runtime
// commands whose domain behavior lives outside the sessionruntime package.
func (m *Manager) SetCommandHandler(handler func(context.Context, Command) error) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.commandHandler = handler
	m.mu.Unlock()
}

// SetDecisionStore installs the PostgreSQL-backed decision authority used by
// every response transport and by waiting-decision recovery.
func (m *Manager) SetDecisionStore(store DecisionStore) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.decisionStore = store
	m.mu.Unlock()
}

// SetTerminalObserver installs the application-owned sink for authoritative
// durable run outcomes. The callback is invoked synchronously without holding
// the manager lock, and may be called more than once for the same run when a
// fenced terminal transition is replayed.
func (m *Manager) SetTerminalObserver(observer func(context.Context, TerminalRun)) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.terminalObserver = observer
	m.mu.Unlock()
}

// SetDecisionFinalizer closes durable decisions before a run becomes terminal.
// A failure retains ownership so the normal finish retry can complete cleanup.
func (m *Manager) SetDecisionFinalizer(finalizer func(context.Context, RunHandle) error) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.decisionFinalizer = finalizer
	m.mu.Unlock()
}

// SetTerminalReconciler installs a bounded application-owned repair pass for
// terminal runs whose observation was interrupted after the ledger commit.
// The elected reaper invokes it once per tick after its own terminal duties.
func (m *Manager) SetTerminalReconciler(reconciler func(context.Context) error) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.terminalReconciler = reconciler
	m.mu.Unlock()
}

// SetLostRunDecisionCanceller installs run-scoped cleanup for decisions a run
// left pending when it became terminal without its owner's finish path.
func (m *Manager) SetLostRunDecisionCanceller(canceller func(context.Context, string, string, string, int64, string) error) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.cancelLostRunDecisions = canceller
	m.mu.Unlock()
}

// cancelUnfinalizedDecisions closes the decisions of a run that became
// terminal outside its owner's finish path. That path closes them through the
// decision finalizer before its terminal write; the reaper, graceful shutdown
// and the memory finish handoff end a run without it, and a pending request on
// a terminal run would stay answerable with nothing left to apply the answer.
// The terminal row is authoritative and is never rolled back: a failure here
// is logged, and answering one of those requests repeats the cleanup.
func (m *Manager) cancelUnfinalizedDecisions(ctx context.Context, terminal TerminalRun) {
	if m == nil || terminal.RunID == "" || terminal.BotID == "" || terminal.SessionID == "" {
		return
	}
	m.mu.Lock()
	canceller := m.cancelLostRunDecisions
	m.mu.Unlock()
	if canceller == nil {
		return
	}
	reason := terminal.ErrorCode
	if reason == "" {
		reason = terminal.State
	}
	cancelCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := canceller(cancelCtx, terminal.BotID, terminal.SessionID, terminal.RunID, terminal.FencingToken, reason); err != nil {
		m.logger.WarnContext(ctx, "cancel unfinalized run decisions failed", slog.String("run_id", terminal.RunID), slog.Any("error", err))
	}
}

func (m *Manager) observeTerminalRun(ctx context.Context, run TerminalRun) {
	if m == nil || run.RunID == "" {
		return
	}
	m.mu.Lock()
	observer := m.terminalObserver
	m.mu.Unlock()
	if observer != nil {
		observer(context.WithoutCancel(ctx), run)
	}
}

// reconcileAndObserveTerminalRun is reserved for recovery paths where a
// durable terminal commit may still have a live Redis projection. The owner
// happy path already releases that projection before observation.
func (m *Manager) reconcileAndObserveTerminalRun(ctx context.Context, run TerminalRun) {
	if m == nil || run.RunID == "" {
		return
	}
	if err := m.reconcileTerminalLive(context.WithoutCancel(ctx), run); err != nil {
		m.logger.WarnContext(ctx, "reconcile durable runtime terminal failed", slog.Any("error", err), slog.String("run_id", run.RunID))
	}
	m.observeTerminalRun(ctx, run)
}

// reconcileTerminalLive repairs the Redis side of a terminal commit that
// outlived its owner. Unlike ordinary owner release, this path is allowed after
// lease expiry. The backend atomically verifies the exact durable token against
// the surviving snapshot (or the lease ref for older snapshots).
func (m *Manager) reconcileTerminalLive(ctx context.Context, terminal TerminalRun) error {
	if m == nil || m.distributed == nil || terminal.FencingToken <= 0 {
		return nil
	}
	key := Key{BotID: terminal.BotID, SessionID: terminal.SessionID}
	current, ok, err := m.backend.Load(ctx, key)
	if err != nil {
		return fmt.Errorf("load runtime snapshot for terminal reconciliation: %w", err)
	}
	if !ok || current.CurrentRunView == nil || current.CurrentRunView.RunID != terminal.RunID {
		return nil
	}
	run := current.CurrentRunView
	status := liveRunStatus(ledger.State(terminal.State))
	pendingDecision := false
	for _, message := range run.Messages {
		pendingDecision = pendingDecision || message.UserInput != nil && (message.UserInput.Status == "pending" || message.UserInput.CanRespond) ||
			message.Approval != nil && (message.Approval.Status == "pending" || message.Approval.CanApprove)
	}
	if run.Status == status && run.OwnerLeaseExpiresAt == nil && run.ProposedTerminalStatus == "" && !pendingDecision {
		return nil
	}
	ref := RunRef{BotID: key.BotID, SessionID: key.SessionID, RunID: run.RunID, OwnerID: run.OwnerID, Generation: run.Generation, FencingToken: terminal.FencingToken}
	if run.FencingToken > 0 && run.FencingToken < terminal.FencingToken {
		// Graceful handoff advanced the DB fence without replacing this old
		// receipt. A durable terminal outcome supersedes an older same-run
		// projection. CAS against that exact receipt; a concurrent successor
		// receipt or a different run still fails the backend's ownership check.
		ref.FencingToken = run.FencingToken
	}
	snapshot, changed, err := m.distributed.ReconcileTerminalRun(ctx, key, ref, func(snapshot Snapshot, now time.Time) (Snapshot, bool, error) {
		run := snapshot.CurrentRunView
		if run == nil || run.RunID != ref.RunID || run.Generation != ref.Generation || run.OwnerID != ref.OwnerID {
			return snapshot, false, ErrRunOwnershipLost
		}
		snapshot.Seq++
		snapshot.UpdatedAt = now
		run.Status = status
		run.FencingToken = terminal.FencingToken
		run.UpdatedAt = now
		run.OwnerLeaseExpiresAt = nil
		run.ProposedTerminalStatus = ""
		run.FinishProposedAt = nil
		run.Retry = nil
		run.ErrorCode = strings.TrimSpace(terminal.ErrorCode)
		if status == RunStatusCompleted || status == RunStatusAborted {
			run.ErrorCode = ""
		}
		for i := range run.Messages {
			message := &run.Messages[i]
			if message.UserInput != nil {
				message.UserInput.CanRespond = false
				if message.UserInput.Status == "pending" {
					message.UserInput.Status = "canceled"
				}
			}
			if message.Approval != nil {
				message.Approval.CanApprove = false
				if message.Approval.Status == "pending" {
					message.Approval.Status = "cancelled"
				}
			}
		}
		return snapshot, true, nil
	})
	if err != nil {
		if errors.Is(err, ErrRunOwnershipLost) {
			return nil
		}
		return fmt.Errorf("reconcile durable runtime terminal to live state: %w", err)
	}
	if !changed {
		return nil
	}
	delta := runtimeRunPatch(snapshot, true, true, true)
	if err := m.publishRuntimeDelta(ctx, snapshot, terminal.RunID, delta); err != nil {
		m.logger.WarnContext(ctx, "publish reconciled runtime terminal failed; subscribers will reload snapshot", slog.Any("error", err), slog.String("run_id", terminal.RunID))
	}
	m.forgetLocalControlForHandle(ctx, RunHandle{
		BotID: terminal.BotID, SessionID: terminal.SessionID, RunID: terminal.RunID,
		Generation: ref.Generation, FencingToken: terminal.FencingToken,
	})
	return nil
}

func (m *Manager) reconcileTerminalRuns(ctx context.Context) error {
	if m == nil {
		return nil
	}
	var errs []error
	if err := m.reconcileLocalFinishHandoffs(context.WithoutCancel(ctx)); err != nil {
		errs = append(errs, err)
	}
	m.mu.Lock()
	reconciler := m.terminalReconciler
	m.mu.Unlock()
	if reconciler != nil {
		if err := reconciler(context.WithoutCancel(ctx)); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (m *Manager) handoffLocalDurableFinish(handle RunHandle) {
	if m == nil || m.distributed != nil {
		return
	}
	handle = handle.normalized()
	if !handle.valid() {
		return
	}
	m.mu.Lock()
	m.localFinishHandoffs[scopedRunControlKey(handle.BotID, handle.SessionID, handle.RunID)] = handle
	m.mu.Unlock()
}

// reconcileLocalFinishHandoffs gives the memory backend the same bounded-owner
// behavior Redis gets from lease expiry. There is no lease index in memory, so
// the elected local reaper retries the abandoned durable transition directly.
// A prepared outcome still wins over the lost fallback in Finalize.
func (m *Manager) reconcileLocalFinishHandoffs(ctx context.Context) error {
	if m == nil || m.distributed != nil {
		return nil
	}
	m.mu.Lock()
	handles := make([]RunHandle, 0, len(m.localFinishHandoffs))
	for _, handle := range m.localFinishHandoffs {
		handles = append(handles, handle)
	}
	m.mu.Unlock()

	var errs []error
	for _, handle := range handles {
		terminal, err := m.finalizeLedgerRun(ctx, handle, RunStatusLost, runErrorOwnerLeaseExpired)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		status := liveRunStatus(ledger.State(terminal.State))
		changed, liveErr := m.finishRunState(ctx, handle, status, terminal.ErrorCode)
		if liveErr != nil && !errors.Is(liveErr, ErrRunOwnershipLost) {
			errs = append(errs, liveErr)
			continue
		}
		if errors.Is(liveErr, ErrRunOwnershipLost) && !changed && m.projectionHoldsActiveRun(ctx, handle) {
			errs = append(errs, liveErr)
			continue
		}
		m.cleanupFinishedRun(context.WithoutCancel(ctx), handle)
		m.cancelUnfinalizedDecisions(ctx, terminal)
		m.observeTerminalRun(ctx, terminal)
		key := scopedRunControlKey(handle.BotID, handle.SessionID, handle.RunID)
		m.mu.Lock()
		if current, ok := m.localFinishHandoffs[key]; ok && current.Generation == handle.Generation && current.FencingToken == handle.FencingToken {
			delete(m.localFinishHandoffs, key)
		}
		m.mu.Unlock()
	}
	return errors.Join(errs...)
}

// projectionHoldsActiveRun reports whether the live projection still shows
// handle's run as active, the only state a durable terminal has to release.
// A projection it cannot read is assumed to.
func (m *Manager) projectionHoldsActiveRun(ctx context.Context, handle RunHandle) bool {
	snapshot, ok, err := m.backend.Load(ctx, handle.key())
	if err != nil {
		return true
	}
	return ok && runMatchesHandle(snapshot.CurrentRunView, handle) && isActiveRunStatus(snapshot.CurrentRunView.Status)
}

func (m *Manager) Start(ctx context.Context) error {
	if m == nil {
		return nil
	}
	if m.isClosed() {
		return ErrManagerClosed
	}
	if checker, ok := m.distributed.(startupHealthChecker); ok {
		if err := checker.CheckHealth(ctx); err != nil {
			return err
		}
	}
	// The reaper runs on both backends. A single memory instance still needs the
	// generation sweep — its previous process owned runs that no live backend
	// remembers — and still needs orphan repair.
	if err := m.startReaper(ctx); err != nil {
		return err
	}
	if m.distributed == nil {
		return nil
	}
	commandCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stopStartupCancellation := context.AfterFunc(ctx, cancel)
	sub, err := m.distributed.SubscribeCommands(commandCtx, m.ownerID)
	if err != nil {
		stopStartupCancellation()
		cancel()
		if m.isClosed() {
			return ErrManagerClosed
		}
		if startupErr := ctx.Err(); startupErr != nil {
			return startupErr
		}
		return err
	}
	stopCommands := sync.OnceFunc(func() {
		cancel()
		sub.Close()
	})
	if !stopStartupCancellation() {
		stopCommands()
		if err := ctx.Err(); err != nil {
			return err
		}
		return context.Canceled
	}
	commandDone := make(chan struct{})
	m.mu.Lock()
	if m.isClosed() {
		m.mu.Unlock()
		stopCommands()
		return ErrManagerClosed
	}
	if m.commandCancel != nil || m.commandDone != nil {
		m.mu.Unlock()
		stopCommands()
		return errors.New("session runtime manager is already started")
	}
	m.commandCancel = stopCommands
	m.commandDone = commandDone
	m.mu.Unlock()
	go func() {
		jobs := make(chan Command, m.commandWorkers)
		rejected := make(chan Command, defaultCommandRejectBacklog)
		var workers sync.WaitGroup
		for range m.commandWorkers {
			workers.Add(1)
			go func() {
				defer workers.Done()
				for cmd := range jobs {
					m.applyCommand(commandCtx, cmd)
					m.releaseCommandAdmission(cmd)
				}
			}()
		}
		workers.Add(1)
		go func() {
			defer workers.Done()
			for cmd := range rejected {
				m.publishCommandResult(commandCtx, cmd, ErrCommandBusy)
				m.releaseCommandAdmission(cmd)
			}
		}()
		defer func() {
			close(jobs)
			close(rejected)
			workers.Wait()
			close(commandDone)
		}()
		for {
			select {
			case <-commandCtx.Done():
				return
			case cmd, ok := <-sub.C:
				if !ok {
					return
				}
				if strings.TrimSpace(cmd.Type) == CommandResult {
					m.applyCommand(commandCtx, cmd)
					continue
				}
				if !m.admitCommand(cmd) {
					continue
				}
				select {
				case jobs <- cmd:
				default:
					select {
					case rejected <- cmd:
					case <-commandCtx.Done():
						m.releaseCommandAdmission(cmd)
						return
					}
				}
			}
		}
	}()
	return nil
}

// startReaper is a no-op without a ledger: there is nothing durable to reap, so
// backend-only tests can isolate the live reservation algorithms.
func (m *Manager) startReaper(ctx context.Context) error {
	if m.runs == nil || m.liveness == nil {
		return nil
	}
	tune := m.tuning
	if m.distributed == nil {
		// A memory generation ends with its process, and a memory backend is
		// single-instance by configuration, so a stale generation is never an
		// owner reconnecting through a blip. Waiting out the grace would only
		// keep parked decisions unanswerable after a restart.
		tune.backendLossGrace = 0
	}
	reaper := NewReaper(m.runs, m.liveness, tune, m.ownerID, m.logger)
	reaper.SetWaitingDecisionRecoverer(m.recoverWaitingDecision)
	reaper.SetTerminalLiveReconciler(m.reconcileTerminalLive)
	reaper.SetTerminalObserver(m.observeTerminalRun)
	reaper.SetTerminalReconciler(m.reconcileTerminalRuns)
	reaper.SetUnfinalizedDecisionCanceller(m.cancelUnfinalizedDecisions)
	if err := reaper.Start(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	m.reaper = reaper
	m.mu.Unlock()
	return nil
}

func (m *Manager) Close() error {
	return m.CloseContext(context.Background())
}

func (m *Manager) CloseContext(ctx context.Context) error {
	if m == nil {
		return nil
	}
	if m.closeCh != nil {
		m.closeAdmission()
	}
	shutdownCtx := context.WithoutCancel(ctx)
	m.shutdownOnce.Do(func() {
		go func() {
			m.shutdownErr = m.shutdown(shutdownCtx)
			close(m.shutdownDone)
		}()
	})
	select {
	case <-m.shutdownDone:
		return m.shutdownErr
	default:
	}
	select {
	case <-m.shutdownDone:
		return m.shutdownErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *Manager) shutdown(ctx context.Context) error {
	m.mu.Lock()
	commandCancel := m.commandCancel
	commandDone := m.commandDone
	reaper := m.reaper
	m.commandCancel = nil
	m.commandDone = nil
	m.reaper = nil
	pendingCommands := make([]*commandWaiter, 0, len(m.pendingCommands))
	for commandID, waiters := range m.pendingCommands {
		for pending := range waiters {
			pendingCommands = append(pendingCommands, pending)
		}
		delete(m.pendingCommands, commandID)
	}
	m.mu.Unlock()
	if commandCancel != nil {
		commandCancel()
	}
	for _, pending := range pendingCommands {
		pending.result <- ErrManagerClosed
	}
	releaseErr := m.releaseAllLocalRuns(ctx)
	controlErr := m.stopAllLocalControls(ctx)
	if commandDone != nil {
		<-commandDone
	}
	// Hand leadership back before the backend closes, so a peer picks it up on
	// its next tick instead of waiting out the lease.
	var reaperErr error
	if reaper != nil {
		reaperErr = reaper.Close(ctx)
	}
	m.subscriptionsMu.Lock()
	m.subscriptionsClosed = true
	m.subscriptionsMu.Unlock()
	var backendErr error
	if m.backend != nil {
		backendErr = m.backend.Close()
	}
	m.subscriptionsWG.Wait()
	return errors.Join(releaseErr, controlErr, reaperErr, backendErr)
}

// OwnerID returns this manager's stable execution-owner identity.
func (m *Manager) OwnerID() string {
	if m == nil {
		return ""
	}
	return m.ownerID
}

// LivenessGeneration returns the current live-backend incarnation for
// application-owned recovery code. It is read-only; ownership still changes
// only through the durable fenced claim.
func (m *Manager) LivenessGeneration(ctx context.Context) (string, error) {
	if m == nil {
		return "", ErrManagerClosed
	}
	return m.livenessGeneration(ctx)
}

// runStart is one live reservation request. It is a struct rather than a
// parameter list because durable admission and backend-only test fixtures differ
// only in whether they carry a fencing token, and that difference should be
// visible at the call site instead of being a positional zero.
type runStart struct {
	configurationOnly bool
	botID             string
	sessionID         string
	runID             string
	// fencingToken is the durable ownership token from the ledger claim. Zero
	// means this reservation has no ledger row, so it gets no lease index entry
	// either: there would be nothing for the reaper to transition.
	fencingToken int64
	// turnID is the durable turn this run writes into. It reaches the published
	// run view so every subscriber can line the run up against history, not just
	// the caller that admitted it.
	turnID string
	// turnPosition is the sequence admission drew alongside turnID. It travels
	// with the id because the two are only usable together: a subscriber that
	// knows the turn's name but not its place cannot order it.
	turnPosition int64
	// invocationID is the caller's intent identity, threaded from admission into
	// the published run view; see CurrentRunView.InvocationID.
	invocationID    string
	builder         func(context.Context, RunHandle) (RunAdmissionView, error)
	ownershipCancel context.CancelCauseFunc
	abortCh         chan<- struct{}
	cancel          context.CancelFunc
	injectCh        chan<- turn.InjectMessage
}

// startRun reserves the session's single live slot and returns the cursor the
// reservation landed on, so a caller can tell a client where in the session's
// event stream its run became observable. The cursor is returned rather than
// read back afterwards because it is only exact at the moment of the activating
// write: the run publishes deltas from then on, and any later read would report
// a position past the one this reservation created.
func (m *Manager) startRun(ctx context.Context, start runStart) (RunHandle, Cursor, error) {
	botID := start.botID
	sessionID := start.sessionID
	runID := start.runID
	builder := start.builder
	ownershipCancel := start.ownershipCancel
	abortCh := start.abortCh
	cancel := start.cancel
	injectCh := start.injectCh
	if m == nil || m.backend == nil {
		if ownershipCancel != nil {
			ownershipCancel(ErrRunOwnershipLost)
		}
		return RunHandle{}, Cursor{}, nil
	}
	botID = strings.TrimSpace(botID)
	sessionID = strings.TrimSpace(sessionID)
	runID = strings.TrimSpace(runID)
	if botID == "" || sessionID == "" || runID == "" {
		if ownershipCancel != nil {
			ownershipCancel(ErrRunOwnershipLost)
		}
		return RunHandle{}, Cursor{}, errors.New("bot_id, session_id, and run_id are required")
	}
	if builder == nil {
		if ownershipCancel != nil {
			ownershipCancel(ErrRunOwnershipLost)
		}
		return RunHandle{}, Cursor{}, errors.New("runtime admission builder is required")
	}
	if err := ctx.Err(); err != nil {
		if ownershipCancel != nil {
			ownershipCancel(ErrRunOwnershipLost)
		}
		return RunHandle{}, Cursor{}, err
	}

	admissionCtx, admissionCancel := context.WithCancel(ctx)
	defer admissionCancel()
	ctx = admissionCtx

	runGeneration := m.newGeneration()
	handle := RunHandle{
		BotID: botID, SessionID: sessionID, RunID: runID, OwnerID: m.ownerID,
		TurnID: start.turnID, TurnPosition: start.turnPosition,
		Generation: runGeneration, FencingToken: start.fencingToken,
	}
	if handle.FencingToken > 0 {
		ctx = runtimefence.WithContext(ctx, runtimefence.Fence{
			BotID:     handle.BotID,
			SessionID: handle.SessionID,
			Token:     handle.FencingToken,
		})
	}
	lifecycleCtx, lifecycleCancel := context.WithCancel(context.WithoutCancel(ctx))
	ctrl := &runControl{
		botID:           botID,
		sessionID:       sessionID,
		runID:           runID,
		ownerID:         m.ownerID,
		turnID:          start.turnID,
		turnPosition:    start.turnPosition,
		generation:      runGeneration,
		fencingToken:    start.fencingToken,
		abortCh:         abortCh,
		cancel:          cancel,
		admissionCancel: admissionCancel,
		lifecycleCtx:    lifecycleCtx,
		lifecycleCancel: lifecycleCancel,
		injectCh:        injectCh,
		converter:       chatview.NewUIMessageStreamConverter(),
		leaseChanged:    make(chan struct{}, 1),
		ready:           make(chan struct{}),
		ownershipCancel: ownershipCancel,
	}
	defer ctrl.markReady()
	m.mu.Lock()
	if err := ctx.Err(); err != nil {
		m.mu.Unlock()
		ctrl.revokeOwnership(ErrRunOwnershipLost)
		return RunHandle{}, Cursor{}, err
	}
	select {
	case <-m.closeCh:
		m.mu.Unlock()
		ctrl.revokeOwnership(ErrRunOwnershipLost)
		return RunHandle{}, Cursor{}, ErrManagerClosed
	default:
	}
	controlKey := scopedRunControlKey(botID, sessionID, runID)
	if _, exists := m.controls[controlKey]; exists {
		m.mu.Unlock()
		ctrl.revokeOwnership(ErrRunOwnershipLost)
		return RunHandle{}, Cursor{}, fmt.Errorf("run_id %q is already owned by this runtime manager", runID)
	}
	m.controls[controlKey] = ctrl
	m.mu.Unlock()

	localLeaseStarted := time.Now()
	now, err := m.backend.Now(ctx)
	if err != nil {
		m.removeLocalControl(runID, ctrl)
		return RunHandle{}, Cursor{}, fmt.Errorf("load runtime backend time: %w", err)
	}
	key := Key{BotID: botID, SessionID: sessionID}
	ownerID := ""
	var leaseExpiresAt *time.Time
	if m.distributed != nil {
		ownerID = m.ownerID
		expiresAt := now.Add(m.ownerLeaseTTL)
		leaseExpiresAt = &expiresAt
		// The backend claim below is authoritative, but a local deadline must
		// exist before it returns so an abort can cancel blocked admission.
		ctrl.setLeaseValidUntil(localLeaseStarted.Add(m.ownerLeaseTTL))
	}
	epoch := m.newEpoch()
	var expiredRef RunRef
	claim := func(snapshot Snapshot, _ bool) (Snapshot, bool, error) {
		if snapshot.CurrentRunView != nil && isActiveRunStatus(snapshot.CurrentRunView.Status) && snapshot.CurrentRunView.RunID != runID {
			if m.distributed == nil || !m.markLostIfExpired(&snapshot, now) {
				return snapshot, false, fmt.Errorf("session %q already has an active runtime run", sessionID)
			}
			expiredRef = runRefForRun(snapshot.BotID, snapshot.SessionID, snapshot.CurrentRunView)
		}
		snapshot.BotID = botID
		snapshot.SessionID = sessionID
		if strings.TrimSpace(snapshot.Epoch) == "" {
			snapshot.Epoch = epoch
		}
		snapshot.Seq++
		snapshot.UpdatedAt = now
		snapshot.CurrentRunView = &CurrentRunView{
			RunID:               runID,
			TurnID:              start.turnID,
			TurnPosition:        start.turnPosition,
			InvocationID:        start.invocationID,
			ConfigurationOnly:   start.configurationOnly,
			Generation:          runGeneration,
			FencingToken:        start.fencingToken,
			Status:              RunStatusAdmitting,
			OwnerID:             ownerID,
			OwnerLeaseExpiresAt: leaseExpiresAt,
			StartedAt:           now,
			UpdatedAt:           now,
			Messages:            []chatview.UIMessage{},
		}
		return snapshot, true, nil
	}
	claimedSnapshot, changed, err := m.reserveLiveRun(ctx, key, RunRef{
		BotID: botID, SessionID: sessionID, RunID: runID, OwnerID: m.ownerID, Generation: runGeneration, FencingToken: start.fencingToken,
	}, claim)
	if err != nil {
		if ctrl.abortWasRequested() {
			reconcileErr := m.reconcileCanceledRunClaim(context.WithoutCancel(ctx), ctrl)
			if reconcileErr == nil {
				return RunHandle{}, Cursor{}, context.Canceled
			}
			m.removeLocalControl(runID, ctrl)
			return RunHandle{}, Cursor{}, errors.Join(err, reconcileErr)
		}
		m.removeLocalControl(runID, ctrl)
		return RunHandle{}, Cursor{}, err
	}
	if !changed {
		m.removeLocalControl(runID, ctrl)
		return RunHandle{}, Cursor{}, nil
	}
	abortRequested, abortOwner := ctrl.establishClaimForAbort()
	if abortRequested {
		if abortOwner {
			abortErr := m.abortClaimedAdmission(context.WithoutCancel(ctx), ctrl)
			if abortErr != nil {
				return RunHandle{}, Cursor{}, abortErr
			}
		}
		return RunHandle{}, Cursor{}, context.Canceled
	}
	if err := m.publishRuntimeDelta(context.WithoutCancel(ctx), claimedSnapshot, runID, RuntimeDelta{CurrentRunView: claimedSnapshot.CurrentRunView}); err != nil {
		m.logger.WarnContext(ctx, "publish admitting runtime checkpoint failed; subscribers will reconcile from snapshot", slog.Any("error", err), slog.String("run_id", runID))
	}
	if expiredRef.RunID != "" && m.distributed != nil {
		_, _ = m.distributed.DeleteRunRef(context.WithoutCancel(ctx), expiredRef)
	}
	if m.distributed != nil {
		localRenewalStarted := time.Now()
		confirmCtx, confirmCancel := context.WithDeadline(context.WithoutCancel(ctx), ctrl.leaseDeadline())
		renewedAt, renewErr := m.backend.Now(confirmCtx)
		if renewErr == nil {
			renewErr = m.distributed.RenewLease(confirmCtx, key, runID, m.ownerID, runGeneration, renewedAt, renewedAt.Add(m.ownerLeaseTTL))
		}
		confirmCancel()
		if renewErr != nil {
			ctrl.markReady()
			if m.isClosed() {
				m.removeLocalControl(runID, ctrl)
				return RunHandle{}, Cursor{}, ErrManagerClosed
			}
			if errors.Is(renewErr, ErrRunOwnershipLost) || !ctrl.leaseIsValidAt(time.Now()) {
				m.removeLocalControl(runID, ctrl)
				renewErr = ErrRunOwnershipLost
			} else {
				_, _ = m.finishRun(context.WithoutCancel(ctx), handle, RunStatusErrored, "", renewErr)
			}
			return RunHandle{}, Cursor{}, fmt.Errorf("confirm runtime owner lease: %w", renewErr)
		}
		deadline := localRenewalStarted.Add(m.ownerLeaseTTL)
		if !time.Now().Before(deadline) {
			ctrl.markReady()
			m.removeLocalControl(runID, ctrl)
			if m.isClosed() {
				return RunHandle{}, Cursor{}, ErrManagerClosed
			}
			return RunHandle{}, Cursor{}, fmt.Errorf("confirm runtime owner lease: %w", ErrRunOwnershipLost)
		}
		ctrl.setLeaseValidUntil(deadline)
		m.startLeaseRenewal(context.WithoutCancel(ctx), ctrl)
	}
	admission, err := builder(ctx, handle)
	if err != nil {
		ctrl.markReady()
		m.finishUnadmittedRun(ctx, handle, err)
		return RunHandle{}, Cursor{}, err
	}
	if m.isClosed() {
		return RunHandle{}, Cursor{}, ErrManagerClosed
	}
	if m.localControlForHandle(handle) != ctrl {
		return RunHandle{}, Cursor{}, ErrRunOwnershipLost
	}
	admission, err = normalizeRunAdmission(admission)
	if err != nil {
		ctrl.markReady()
		_, _ = m.finishRun(context.WithoutCancel(ctx), handle, RunStatusErrored, "", err)
		return RunHandle{}, Cursor{}, err
	}
	activated, changed, err := m.updateActiveAndPublish(context.WithoutCancel(ctx), handle, func(snapshot Snapshot, now time.Time) (Snapshot, bool, error) {
		if m.isClosed() {
			return snapshot, false, ErrManagerClosed
		}
		if m.localControlForHandle(handle) != ctrl {
			return snapshot, false, ErrRunOwnershipLost
		}
		run := snapshot.CurrentRunView
		if run.RunID == runID && m.runOwnerMatches(run) && strings.EqualFold(run.Status, RunStatusAborting) {
			return snapshot, false, context.Canceled
		}
		if run.RunID != runID || !m.runOwnerMatches(run) || !strings.EqualFold(run.Status, RunStatusAdmitting) {
			return snapshot, false, errors.New("reserved runtime run is no longer owned by this manager")
		}
		snapshot.Seq++
		snapshot.UpdatedAt = now
		run.Status = RunStatusRunning
		run.Operation = admission.Operation
		run.ResumeTurn = admission.ResumeTurn
		switch {
		case admission.RequestUserTurn != nil:
			run.UserTurns = []chatview.UITurn{*admission.RequestUserTurn}
		case admission.Operation != nil && admission.Operation.ReplacementUserTurn != nil:
			run.UserTurns = []chatview.UITurn{*admission.Operation.ReplacementUserTurn}
		}
		// The runtime allocated this turn's position, so it is the one that can
		// name it. An admission builder only knows what the caller submitted;
		// leaving the request turn unnumbered would push the client back onto
		// the timestamp ordering SR-TURN-001 rules out.
		stampRunTurnPosition(run)
		run.UpdatedAt = now
		return snapshot, true, nil
	}, func(snapshot Snapshot) RuntimeDelta {
		return RuntimeDelta{CurrentRunView: snapshot.CurrentRunView}
	})
	if err != nil || !changed {
		ctrl.markReady()
		if errors.Is(err, ErrManagerClosed) || errors.Is(err, ErrRunOwnershipLost) {
			return RunHandle{}, Cursor{}, err
		}
		if err == nil {
			err = errors.New("reserved runtime run could not be activated")
		}
		m.finishUnadmittedRun(ctx, handle, err)
		return RunHandle{}, Cursor{}, err
	}
	if !ctrl.completeAdmissionForAbort() {
		return RunHandle{}, Cursor{}, context.Canceled
	}
	// Every admitted run — not only edits/retries — changes the visible
	// projection before its messages are persisted (a plain user turn already
	// commits visible content at admission). Notify cached-view observers
	// before the admitted run returns to its caller and starts generating.
	m.observeAdmission(botID, sessionID)
	ctrl.markReady()
	return handle, activated.cursor(), nil
}

func (m *Manager) reconcileCanceledRunClaim(ctx context.Context, ctrl *runControl) error {
	if ctrl == nil {
		return nil
	}
	snapshot, ok, err := m.backend.Load(ctx, Key{BotID: ctrl.botID, SessionID: ctrl.sessionID})
	if err != nil {
		return fmt.Errorf("reconcile canceled runtime claim: %w", err)
	}
	if !ok || !runMatchesHandle(snapshot.CurrentRunView, ctrl.handle()) {
		m.removeLocalControl(ctrl.runID, ctrl)
		return nil
	}
	if !isActiveRunStatus(snapshot.CurrentRunView.Status) {
		m.cleanupFinishedRun(ctx, ctrl.handle())
		return nil
	}
	if ctrl.claimVisibleAndTakeAbort() {
		return m.abortClaimedAdmission(ctx, ctrl)
	}
	return nil
}

// MarkInlineDecisionRun declares, before the runtime starts prompting, that
// this run's runtime blocks inline on decisions: terminal decision statuses
// resume the run directly. Runs without the declaration keep the native park
// semantics (only EventAgentStart resumes), so a decision answered faster
// than the parking FinishRun cannot resume — and then complete — the run
// underneath the native re-entry. Scope-keyed (run IDs are unique); the
// caller runs before any decision event, so no generation check is needed.
func (m *Manager) MarkInlineDecisionRun(botID, sessionID, runID string) {
	if m == nil {
		return
	}
	m.localControlForScope(botID, sessionID, runID).markInlineDecisions()
}

// FinishRun ends the run as its owner. The returned TerminalRun is the ledger's
// terminal row when this call reached one, and is zero otherwise: a parked
// decision, a run without a durable row, or an owner that lost the run before
// the ledger answered.
func (m *Manager) FinishRun(ctx context.Context, handle RunHandle, status string) (TerminalRun, error) {
	return m.finishRun(ctx, handle, status, "", nil)
}

// FinishRunWithErrorCode ends the run as FinishRun does and records errorCode,
// a catalog code, as the run's failure. The run records no error text; the
// owner reports its cause in the run's result record. It returns what
// FinishRun returns.
func (m *Manager) FinishRunWithErrorCode(ctx context.Context, handle RunHandle, status, errorCode string) (TerminalRun, error) {
	return m.finishRun(ctx, handle, status, errorCode, nil)
}

// finishUnadmittedRun ends a reserved run whose admission failed. A canceled
// admission is a stop. Any other failure fails the run, and err is its cause.
func (m *Manager) finishUnadmittedRun(ctx context.Context, handle RunHandle, err error) {
	status, cause := RunStatusErrored, err
	if errors.Is(err, context.Canceled) {
		status, cause = RunStatusAborted, nil
	}
	_, _ = m.finishRun(context.WithoutCancel(ctx), handle, status, "", cause)
}

// finishRun is the terminal write behind FinishRun. cause is set only when the
// session runtime itself ends the run; it reaches the terminal observer as
// TerminalRun.Cause.
func (m *Manager) finishRun(ctx context.Context, handle RunHandle, status, errorCode string, cause error) (TerminalRun, error) {
	if m == nil || m.backend == nil {
		return TerminalRun{}, nil
	}
	handle = handle.normalized()
	if !handle.valid() {
		return TerminalRun{}, ErrRunOwnershipLost
	}
	ctrl := m.localControlForHandle(handle)
	if ctrl == nil && m.isClosed() {
		return TerminalRun{}, ErrRunOwnershipLost
	}
	if ctrl != nil && handle.FencingToken <= 0 {
		handle.FencingToken = ctrl.fencingToken
	}
	if strings.TrimSpace(status) == "" && strings.TrimSpace(errorCode) == "" {
		snapshot, ok, err := m.backend.Load(ctx, handle.key())
		if err != nil {
			return TerminalRun{}, err
		}
		if ok && runMatchesHandle(snapshot.CurrentRunView, handle) &&
			strings.EqualFold(snapshot.CurrentRunView.Status, RunStatusWaitingDecision) &&
			ctrl.canParkForDecision() {
			// The native stream ends after emitting a deferred decision. That is
			// a parked execution, not a terminal run: retain ownership and the
			// command executor so the response can resume this same run.
			// Inline runtimes never park on return, including when their
			// decision's terminal notification did not reach this manager.
			ctrl.markDecisionReady()
			return TerminalRun{}, nil
		}
	}
	if ctrl != nil {
		ctrl.stopCommands()
		if ctrl.ownershipWasLost() {
			// Ownership was revoked with cause while the run was executing, so the
			// runner's return describes a cancelled execution, not an outcome. It
			// arrives as a clean stop and would otherwise be stamped `completed`.
			//
			// Failing closed here is what keeps the run reapable. The fencing token
			// is still nominally valid, so a terminal write would land, and once the
			// row is terminal the reaper's transition is a no-op it reports as
			// "nothing to decide" — the run would be durably successful precisely
			// because the process that could not finish it said so last.
			m.forgetLocalControlForHandle(context.WithoutCancel(ctx), handle)
			return TerminalRun{}, ErrRunOwnershipLost
		}
	}
	errorCode = strings.TrimSpace(errorCode)
	status = m.resolveTerminalStatus(ctx, handle, status, errorCode)
	// Name the code before the first attempt, so that a durable finish retry
	// writes the value this attempt would have written.
	errorCode = ledgerFailureCode(terminalLedgerState(status, errorCode), errorCode)
	prepared, err := m.prepareLedgerFinish(
		ctx,
		handle,
		status,
		errorCode,
		strings.TrimSpace(status) != "" || errorCode != "",
	)
	if err != nil {
		if errors.Is(err, ErrRunOwnershipLost) && prepared.State.Terminal() {
			terminal := terminalRunFromLedger(prepared)
			m.reconcileAndObserveTerminalRun(ctx, terminal)
			m.forgetLocalControlForHandle(context.WithoutCancel(ctx), handle)
			return terminal, err
		} else if !errors.Is(err, ErrRunOwnershipLost) && !errors.Is(err, errInvalidOwnerTerminalState) {
			m.scheduleDurableFinishRetry(context.WithoutCancel(ctx), ctrl, status, errorCode, cause)
		}
		return TerminalRun{}, err
	}
	if prepared.State == ledger.StateWaitingDecision {
		if ctrl != nil {
			ctrl.markDecisionReady()
		}
		return TerminalRun{}, nil
	}
	if prepared.State == ledger.StateFinishing {
		status = liveRunStatus(prepared.ProposedState)
		errorCode = strings.TrimSpace(prepared.ProposedErrorCode)
	} else if prepared.State.Terminal() {
		status = liveRunStatus(prepared.State)
		errorCode = strings.TrimSpace(prepared.ErrorCode)
	}
	m.mu.Lock()
	finalizeDecisions := m.decisionFinalizer
	m.mu.Unlock()
	if finalizeDecisions != nil {
		if err := finalizeDecisions(ctx, handle); err != nil {
			m.scheduleDurableFinishRetry(context.WithoutCancel(ctx), ctrl, status, errorCode, cause)
			return TerminalRun{}, fmt.Errorf("finalize runtime decisions: %w", err)
		}
	}
	terminal, err := m.finalizeLedgerRun(ctx, handle, status, errorCode)
	if terminal.RunID != "" {
		terminal.Cause = cause
		defer m.observeTerminalRun(ctx, terminal)
	}
	if err != nil {
		if errors.Is(err, ErrRunOwnershipLost) && terminal.RunID != "" {
			// A newer fence already made this run terminal. This owner cannot
			// release shared state, but it must stop its stale local control and
			// lease renewal before the authoritative outcome is observed.
			m.forgetLocalControlForHandle(context.WithoutCancel(ctx), handle)
		} else if !errors.Is(err, ErrRunOwnershipLost) && !errors.Is(err, errInvalidOwnerTerminalState) {
			m.scheduleDurableFinishRetry(context.WithoutCancel(ctx), ctrl, status, errorCode, cause)
		}
		// The lease is deliberately left alone: it is the only pointer the
		// reaper has to this run. Renewal continues while this owner retries the
		// durable transition; if ownership is lost, expiry hands the prepared
		// proposal to the reaper. The terminal newer-fence case above is the
		// exception: no reaping remains.
		return terminal, err
	}
	changed, err := m.finishRunState(ctx, handle, status, errorCode)
	if err == nil || changed {
		m.cleanupFinishedRun(context.WithoutCancel(ctx), handle)
		return terminal, err
	}
	if errors.Is(err, ErrRunOwnershipLost) {
		snapshot, ok, loadErr := m.backend.Load(context.WithoutCancel(ctx), handle.key())
		// This owner's terminal write landed and then a history reset dropped
		// the run from the projection: nothing is left to release.
		released := terminal.Applied && loadErr == nil && (!ok || snapshot.CurrentRunView == nil)
		if released || loadErr == nil && ok && runMatchesHandle(snapshot.CurrentRunView, handle) && !isActiveRunStatus(snapshot.CurrentRunView.Status) {
			m.cleanupFinishedRun(context.WithoutCancel(ctx), handle)
			return terminal, nil
		}
		m.forgetLocalControlForHandle(context.WithoutCancel(ctx), handle)
		return terminal, err
	}
	if ctrl != nil && m.localControlForHandle(handle) == ctrl {
		retryCtx := context.WithoutCancel(ctx)
		ctrl.finishRetryOnce.Do(func() {
			go m.retryFinishRun(retryCtx, ctrl, status, errorCode)
		})
	}
	return terminal, err
}

func (m *Manager) scheduleDurableFinishRetry(
	ctx context.Context,
	ctrl *runControl,
	status, errorCode string,
	cause error,
) {
	if m == nil || ctrl == nil || m.localControlForHandle(ctrl.handle()) != ctrl {
		return
	}
	ctrl.durableFinishRetryOnce.Do(func() {
		go m.retryDurableFinish(ctx, ctrl, status, errorCode, cause)
	})
}

func (m *Manager) retryDurableFinish(
	ctx context.Context,
	ctrl *runControl,
	status, errorCode string,
	cause error,
) {
	retryCtx, cancel := context.WithTimeout(ctx, m.durableFinishRetryBudget)
	defer cancel()
	delay := 100 * time.Millisecond
	for {
		timer := time.NewTimer(delay)
		select {
		case <-m.closeCh:
			timer.Stop()
			return
		case <-retryCtx.Done():
			timer.Stop()
			if errors.Is(retryCtx.Err(), context.DeadlineExceeded) {
				m.logger.WarnContext(ctx, "durable runtime finish retry budget exhausted; handing convergence to reaper",
					slog.String("run_id", ctrl.runID),
					slog.Duration("retry_budget", m.durableFinishRetryBudget))
				m.forgetLocalControlForHandle(context.WithoutCancel(ctx), ctrl.handle())
				m.handoffLocalDurableFinish(ctrl.handle())
			}
			return
		case <-timer.C:
		}
		if m.localControlForHandle(ctrl.handle()) != ctrl {
			return
		}
		_, err := m.finishRun(retryCtx, ctrl.handle(), status, errorCode, cause)
		if err == nil {
			return
		}
		if errors.Is(err, errInvalidOwnerTerminalState) {
			return
		}
		if errors.Is(err, ErrRunOwnershipLost) || errors.Is(err, ErrManagerClosed) {
			m.forgetLocalControlForHandle(context.WithoutCancel(ctx), ctrl.handle())
			return
		}
		m.logger.WarnContext(ctx, "retry durable runtime finish failed", slog.Any("error", err), slog.String("run_id", ctrl.runID))
		if delay < time.Second {
			delay *= 2
			if delay > time.Second {
				delay = time.Second
			}
		}
	}
}

// resolveTerminalStatus decides once, for both terminal writes, how a run ended.
//
// An owner is allowed to finish a run without naming an outcome, and that is the
// normal case for a run stopped by something the owner did not do: an abort
// routed in from another server cancels the execution context, so all the owner
// ever sees is a cancellation, and reporting that as this run's own failure
// would contradict the intent already recorded (SR-CTL-001).
//
// Resolving here rather than inside each write is what keeps the two agreeing.
// The durable and live paths derive an unnamed outcome by different rules — an
// empty status with no message reads as `completed` to the ledger, while the
// live release reads `aborting` off the projection — so leaving both to derive
// it independently is how a run ends up durably `completed` and live `aborted`.
func (m *Manager) resolveTerminalStatus(ctx context.Context, handle RunHandle, status, errorCode string) string {
	if status = strings.TrimSpace(status); status != "" {
		return status
	}
	snapshot, ok, err := m.backend.Load(ctx, handle.key())
	if err != nil || !ok || !runMatchesHandle(snapshot.CurrentRunView, handle) {
		// Without the projection there is nothing to derive from, so fall back to
		// the rule the ledger would have applied on its own.
		if strings.TrimSpace(errorCode) != "" {
			return RunStatusErrored
		}
		return RunStatusCompleted
	}
	run := snapshot.CurrentRunView
	switch {
	case strings.TrimSpace(run.ProposedTerminalStatus) != "":
		return strings.TrimSpace(run.ProposedTerminalStatus)
	case strings.EqualFold(run.Status, RunStatusAborting), strings.EqualFold(run.Status, RunStatusAborted):
		return RunStatusAborted
	case strings.TrimSpace(run.ErrorCode) != "", strings.TrimSpace(errorCode) != "":
		return RunStatusErrored
	default:
		return RunStatusCompleted
	}
}

func (m *Manager) finishRunState(ctx context.Context, handle RunHandle, status, errorCode string) (bool, error) {
	admissionTerminal := false
	_, changed, err := m.releaseActiveAndPublish(ctx, handle, func(snapshot Snapshot, now time.Time) (Snapshot, bool, error) {
		run := snapshot.CurrentRunView
		if !isActiveRunStatus(run.Status) {
			return snapshot, false, nil
		}
		if !m.runOwnerMatches(run) {
			return snapshot, false, ErrRunOwnershipLost
		}
		admissionTerminal = strings.EqualFold(run.Status, RunStatusAdmitting)
		finalStatus := status
		if finalStatus == "" {
			finalStatus = RunStatusCompleted
			if strings.EqualFold(snapshot.CurrentRunView.Status, RunStatusAborting) {
				finalStatus = RunStatusAborted
			} else if strings.TrimSpace(snapshot.CurrentRunView.ErrorCode) != "" {
				finalStatus = RunStatusErrored
			}
		}
		snapshot.Seq++
		snapshot.UpdatedAt = now
		snapshot.CurrentRunView.Status = finalStatus
		snapshot.CurrentRunView.UpdatedAt = now
		if errorCode != "" {
			snapshot.CurrentRunView.ErrorCode = errorCode
		}
		if finalStatus == RunStatusCompleted || finalStatus == RunStatusAborted {
			snapshot.CurrentRunView.ErrorCode = ""
		}
		snapshot.CurrentRunView.OwnerLeaseExpiresAt = nil
		snapshot.CurrentRunView.ProposedTerminalStatus = ""
		snapshot.CurrentRunView.FinishProposedAt = nil
		snapshot.CurrentRunView.Retry = nil
		return snapshot, true, nil
	}, func(snapshot Snapshot) RuntimeDelta {
		if admissionTerminal {
			return RuntimeDelta{CurrentRunView: snapshot.CurrentRunView}
		}
		return runtimeRunPatch(snapshot, true, true, m.distributed != nil)
	})
	return changed, err
}

func (m *Manager) retryFinishRun(ctx context.Context, ctrl *runControl, status, errorCode string) {
	if ctrl == nil {
		return
	}
	delay := 100 * time.Millisecond
	for {
		select {
		case <-m.closeCh:
			return
		case <-time.After(delay):
		}
		if m.localControlForHandle(ctrl.handle()) != ctrl {
			return
		}
		changed, err := m.finishRunState(ctx, ctrl.handle(), status, errorCode)
		if err == nil || changed {
			if err != nil {
				m.logger.WarnContext(ctx, "publish runtime finish failed after state commit", slog.Any("error", err), slog.String("run_id", ctrl.runID))
			}
			m.cleanupFinishedRun(ctx, ctrl.handle())
			return
		}
		if errors.Is(err, ErrRunOwnershipLost) {
			m.forgetLocalControlForHandle(ctx, ctrl.handle())
			return
		}
		m.logger.WarnContext(ctx, "retry runtime finish failed", slog.Any("error", err), slog.String("run_id", ctrl.runID))
		if delay < time.Second {
			delay *= 2
			if delay > time.Second {
				delay = time.Second
			}
		}
	}
}

func (m *Manager) cleanupFinishedRun(ctx context.Context, handle RunHandle) {
	handle = handle.normalized()
	ctrl := m.localControlForHandle(handle)
	ref := m.runRefForControl(ctrl)
	m.forgetLocalControlForHandle(ctx, handle)
	if m.distributed == nil {
		return
	}
	if ref.RunID == "" {
		ref = RunRef{BotID: handle.BotID, SessionID: handle.SessionID, RunID: handle.RunID, OwnerID: m.ownerID, Generation: handle.Generation}
	}
	if _, err := m.distributed.DeleteRunRef(context.WithoutCancel(ctx), ref); err != nil {
		m.logger.WarnContext(ctx, "delete finished runtime stream reference failed", slog.Any("error", err), slog.String("run_id", handle.RunID))
	}
}

type agentTerminalProposal struct {
	prepared bool
	status   string
	at       time.Time
}

// prepareAgentTerminalEvent persists the recoverable outcome before the live
// projection enters finishing. Deferred Native decisions retain their run for
// continuation; an inline runtime's terminal event ends execution even if a
// decision notification was lost.
func (m *Manager) prepareAgentTerminalEvent(
	ctx context.Context,
	handle RunHandle,
	event native.StreamEvent,
) (agentTerminalProposal, error) {
	if event.Type != native.EventAgentEnd && event.Type != native.EventAgentAbort {
		return agentTerminalProposal{}, nil
	}
	snapshot, ok, err := m.backend.Load(ctx, handle.key())
	if err != nil {
		return agentTerminalProposal{}, err
	}
	if !ok || !runMatchesHandle(snapshot.CurrentRunView, handle) || !m.runOwnerMatches(snapshot.CurrentRunView) {
		return agentTerminalProposal{}, ErrRunOwnershipLost
	}
	run := snapshot.CurrentRunView
	ctrl := m.localControlForHandle(handle)
	if strings.EqualFold(run.Status, RunStatusWaitingDecision) && ctrl.canParkForDecision() {
		return agentTerminalProposal{}, nil
	}
	// A terminal event that carries a code names the failure its owner
	// classified; the live view's code is only the last stream error it saw.
	errorCode := strings.TrimSpace(event.Code)
	if errorCode == "" {
		errorCode = strings.TrimSpace(run.ErrorCode)
	}
	status := RunStatusCompleted
	switch {
	case errorCode != "":
		status = RunStatusErrored
	case strings.EqualFold(run.Status, RunStatusAborting), event.Type == native.EventAgentAbort:
		status = RunStatusAborted
	}
	prepared, err := m.prepareLedgerFinish(
		ctx,
		handle,
		status,
		errorCode,
		!ctrl.canParkForDecision(),
	)
	if err != nil {
		return agentTerminalProposal{}, err
	}
	if prepared.State == ledger.StateWaitingDecision {
		return agentTerminalProposal{}, nil
	}
	if prepared.State.Terminal() {
		// A repeated terminal event can meet an already-finalized ledger row.
		// prepareLedgerFinish verified this handle's fence; only the same
		// durable outcome may be replayed into the live projection.
		if prepared.State != terminalLedgerState(status, errorCode) {
			return agentTerminalProposal{}, ErrRunOwnershipLost
		}
		return agentTerminalProposal{
			prepared: true,
			status:   liveRunStatus(prepared.State),
			at:       prepared.FinishProposedAt,
		}, nil
	}
	if prepared.State == ledger.StateFinishing {
		status = liveRunStatus(prepared.ProposedState)
		return agentTerminalProposal{
			prepared: true,
			status:   status,
			at:       prepared.FinishProposedAt,
		}, nil
	}
	return agentTerminalProposal{}, ErrRunOwnershipLost
}

func (m *Manager) HandleAgentEvent(ctx context.Context, handle RunHandle, event native.StreamEvent) ([]chatview.UIMessage, error) {
	return m.handleAgentEvent(ctx, handle, event, nil)
}

// HandleAgentEventWithStatus applies an agent event and returns the run status
// from that same serialized mutation. Terminal callers use this instead of a
// second snapshot read so a routed control and terminal event have one winner
// even when a later backend read would fail.
func (m *Manager) HandleAgentEventWithStatus(ctx context.Context, handle RunHandle, event native.StreamEvent) ([]chatview.UIMessage, string, error) {
	status := ""
	messages, err := m.handleAgentEvent(ctx, handle, event, &status)
	return messages, status, err
}

func (m *Manager) handleAgentEvent(ctx context.Context, handle RunHandle, event native.StreamEvent, committedStatus *string) ([]chatview.UIMessage, error) {
	if m == nil || m.backend == nil {
		return nil, nil
	}
	handle = handle.normalized()
	if !handle.valid() {
		return nil, ErrRunOwnershipLost
	}
	ctrl := m.localControlForHandle(handle)
	if ctrl == nil {
		return nil, ErrRunOwnershipLost
	}
	if handle.FencingToken <= 0 {
		handle.FencingToken = ctrl.fencingToken
	}
	if err := waitRunControlReady(ctx, ctrl); err != nil {
		return nil, err
	}
	if m.localControlForHandle(handle) != ctrl {
		return nil, ErrRunOwnershipLost
	}
	inlineDecision := event.InlineDecision || ctrl.inlineDecision(decisionEventID(event))
	switch event.Type {
	case native.EventToolApprovalRequest, native.EventUserInputRequest:
		if pendingDecisionEvent(event) {
			ctrl.beginDecisionWait(decisionEventID(event), event.InlineDecision)
			if err := m.setWaitingDecision(ctx, handle); err != nil {
				return nil, err
			}
		} else if inlineDecision {
			// Runtimes that block inline on the decision (codex, claude, ACP
			// gateway tools) continue the same turn — the LAST terminal
			// status is their resume signal; without this transition their
			// runs stay in waiting_decision forever, and resuming any
			// earlier would mark the run running while sibling decisions
			// still block it. Deferred native decisions stay open regardless of
			// when their terminal statuses land: the stream parks with every
			// raised decision still open, and only the re-entering
			// EventAgentStart clears them and resumes.
			if stillWaiting := ctrl.endDecisionWait(decisionEventID(event)); !stillWaiting {
				if err := m.resumeWaitingDecision(ctx, handle); err != nil {
					return nil, err
				}
			}
		}
	case native.EventAgentStart:
		ctrl.clearDecisionWaits()
		if err := m.resumeWaitingDecision(ctx, handle); err != nil {
			return nil, err
		}
	}

	var messages []chatview.UIMessage
	switch event.Type {
	case native.EventAgentStart:
	case native.EventAgentEnd, native.EventAgentAbort:
		messages = ctrl.converter.ConvertTerminalMessages(event.Messages, agentevent.NoticesFromMetadata(event.Metadata)...)
	case native.EventError:
	default:
		messages = ctrl.converter.HandleEvent(chatview.UIStreamEventFromAgentEvent(event))
	}
	if event.Type == native.EventStepEnd {
		// The marker itself changes nothing visible; it only advances the step
		// cursor that queue steer anchoring waits on.
		ctrl.markStepConsumed(event.StepNumber)
		return nil, nil
	}
	delta, visibleChange := runtimeDeltaForAgentEvent(event, messages)
	if !visibleChange {
		return messages, nil
	}
	if isRunOutputAppend(delta) {
		if err := m.appendRunOutput(ctx, ctrl, delta, messages); err != nil {
			if errors.Is(err, ErrRunOwnershipLost) {
				return nil, err
			}
			return messages, err
		}
		return messages, nil
	}
	terminalProposal, err := m.prepareAgentTerminalEvent(ctx, handle, event)
	if err != nil {
		if errors.Is(err, ErrRunOwnershipLost) {
			return messages, err
		}
		// The output persistence barrier has already succeeded before this event
		// reaches the manager. If PostgreSQL cannot record the crash-recovery
		// proposal, keep the live run active and publish the event; FinishRun will
		// retry the same durable transition, while a crash before then follows the
		// documented running -> lost recovery path.
		m.logger.WarnContext(ctx, "prepare agent terminal proposal failed; deferring durable outcome to finish",
			slog.Any("error", err),
			slog.String("run_id", handle.RunID),
			slog.String("event_type", string(event.Type)))
		terminalProposal = agentTerminalProposal{}
	}

	// Evaluated after the ledger switch above so a terminal decision event
	// sees the set it just shrank: the live projection may only leave
	// waiting_decision when no sibling decision remains open.
	resumeLiveOnTerminal := inlineDecision && !ctrl.decisionWaitActive()
	retryCleared := false
	snapshot, changed, err := m.updateActiveAndPublish(ctx, handle, func(snapshot Snapshot, now time.Time) (Snapshot, bool, error) {
		run := snapshot.CurrentRunView
		// Finalization may replay a durable decision after the run entered
		// finishing. Accept only terminal decision snapshots in that window;
		// ordinary output and new pending requests cannot reopen execution.
		acceptsEvent := run != nil && (isEventAcceptingRunStatus(run.Status) ||
			(strings.EqualFold(run.Status, RunStatusFinishing) && terminalDecisionEvent(event)))
		if !runMatchesHandle(run, handle) || !m.runOwnerMatches(run) || !acceptsEvent {
			return snapshot, false, nil
		}
		snapshot.Seq++
		snapshot.UpdatedAt = now
		run.UpdatedAt = now
		retryCleared = run.Retry != nil
		run.Retry = nil
		if event.Type == native.EventRetry {
			run.Messages = []chatview.UIMessage{}
			run.Retry = &RunRetryView{
				Attempt:    event.Attempt,
				MaxAttempt: event.MaxAttempt,
				DelayMs:    event.RetryDelayMs,
				Reason:     event.RetryReason,
				RetryAt:    now.Add(time.Duration(event.RetryDelayMs) * time.Millisecond),
			}
			retryCleared = false
		}
		for _, msg := range messages {
			run.Messages = upsertUIMessage(run.Messages, msg)
		}
		switch event.Type {
		case native.EventToolApprovalRequest, native.EventUserInputRequest:
			if pendingDecisionEvent(event) {
				run.Status = RunStatusWaitingDecision
			} else if resumeLiveOnTerminal && strings.EqualFold(run.Status, RunStatusWaitingDecision) {
				// The last terminal decision resumes inline runs only; a native
				// run resumes through its re-entering EventAgentStart.
				run.Status = RunStatusRunning
			}
		case native.EventAgentStart:
			if strings.EqualFold(run.Status, RunStatusWaitingDecision) {
				run.Status = RunStatusRunning
			}
		case native.EventAgentEnd:
			if !terminalProposal.prepared {
				return snapshot, true, nil
			}
			run.Status = RunStatusFinishing
			run.ProposedTerminalStatus = terminalProposal.status
			proposedAt := terminalProposal.at
			if proposedAt.IsZero() {
				proposedAt = now
			}
			run.FinishProposedAt = &proposedAt
		case native.EventAgentAbort:
			if !terminalProposal.prepared {
				return snapshot, true, nil
			}
			run.Status = RunStatusFinishing
			run.ProposedTerminalStatus = terminalProposal.status
			proposedAt := terminalProposal.at
			if proposedAt.IsZero() {
				proposedAt = now
			}
			run.FinishProposedAt = &proposedAt
		case native.EventError:
			// The code is what marks the run failed. An error without one is
			// named as the ledger names a failure its owner did not name.
			run.ErrorCode = strings.TrimSpace(event.Code)
			if run.ErrorCode == "" {
				run.ErrorCode = runErrorRunFailed
			}
		}
		return snapshot, true, nil
	}, func(snapshot Snapshot) RuntimeDelta {
		switch event.Type {
		case native.EventAgentEnd, native.EventAgentAbort:
			delta.Run = runtimeRunPatch(snapshot, true, terminalProposal.prepared, false).Run
		case native.EventAgentStart, native.EventToolApprovalRequest, native.EventUserInputRequest:
			delta.Run = runtimeRunPatch(snapshot, true, false, false).Run
		case native.EventError, native.EventRetry:
			delta.Run = runtimeRunPatch(snapshot, false, true, false).Run
		}
		// Retry state rides every patch that follows an event changing it.
		if event.Type == native.EventRetry || retryCleared {
			if delta.Run == nil {
				delta.Run = runtimeRunPatch(snapshot, false, false, false).Run
			}
			if delta.Run != nil {
				delta.Run.setRetry(snapshot.CurrentRunView.Retry)
			}
		}
		return delta
	})
	if err != nil {
		if errors.Is(err, ErrRunOwnershipLost) {
			return nil, err
		}
		return messages, err
	}
	if !changed {
		return nil, nil
	}
	if committedStatus != nil && snapshot.CurrentRunView != nil && snapshot.CurrentRunView.RunID == handle.RunID {
		if terminalProposal.prepared {
			*committedStatus = terminalProposal.status
		} else {
			*committedStatus = snapshot.CurrentRunView.Status
		}
	}
	return messages, nil
}

func (m *Manager) setWaitingDecision(ctx context.Context, handle RunHandle) error {
	if m == nil || m.runs == nil || handle.FencingToken <= 0 {
		return nil
	}
	_, applied, err := m.runs.SetWaitingDecision(ctx, handle.RunID, handle.FencingToken)
	if err != nil {
		return fmt.Errorf("set runtime run waiting decision: %w", err)
	}
	if !applied {
		return ErrRunOwnershipLost
	}
	m.observeWaitingDecision(ctx, handle.BotID, handle.SessionID)
	return nil
}

func (m *Manager) resumeWaitingDecision(ctx context.Context, handle RunHandle) error {
	if m == nil || m.runs == nil || handle.FencingToken <= 0 {
		return nil
	}
	snapshot, ok, err := m.backend.Load(ctx, handle.key())
	if err != nil {
		return fmt.Errorf("load live runtime before decision resume: %w", err)
	}
	if !ok || !runMatchesHandle(snapshot.CurrentRunView, handle) ||
		!strings.EqualFold(snapshot.CurrentRunView.Status, RunStatusWaitingDecision) {
		return nil
	}
	_, applied, err := m.runs.Resume(ctx, handle.RunID, handle.FencingToken)
	if err != nil {
		return fmt.Errorf("resume runtime run after decision: %w", err)
	}
	if !applied {
		return ErrRunOwnershipLost
	}
	return nil
}

// Snapshot returns the session's authoritative runtime view. The live backend
// answers first because it is the only place a run in flight exists; the ledger
// fallback below covers the case where it cannot answer at all.
func (m *Manager) Snapshot(ctx context.Context, botID, sessionID string) (Snapshot, error) {
	if m == nil || m.backend == nil {
		return EmptySnapshot(botID, sessionID), nil
	}
	snapshot, err := m.liveSnapshot(ctx, botID, sessionID)
	if err != nil {
		return Snapshot{}, err
	}
	return m.hydrateSnapshotFromLedger(ctx, snapshot), nil
}

// subscriberSnapshot is Snapshot as a subscriber is sent it. A run read from
// the ledger is not part of the live sequence, and the ledger can change while
// the live cursor stands still, as a history reset does to it. A client
// discards a snapshot that does not move its cursor, so a snapshot with a run
// from the ledger carries an epoch of its own that changes with that run.
//
// live reports that the snapshot is the live projection itself, so its cursor
// names it: while the stored cursor stays there, so does the snapshot.
func (m *Manager) subscriberSnapshot(ctx context.Context, botID, sessionID string) (snapshot Snapshot, live bool, err error) {
	if m == nil || m.backend == nil {
		return EmptySnapshot(botID, sessionID), false, nil
	}
	snapshot, err = m.liveSnapshot(ctx, botID, sessionID)
	if err != nil {
		return Snapshot{}, false, err
	}
	if snapshot.CurrentRunView != nil {
		return snapshot, true, nil
	}
	snapshot = m.hydrateSnapshotFromLedger(ctx, snapshot)
	if run := snapshot.CurrentRunView; run != nil && strings.TrimSpace(snapshot.Epoch) != "" {
		sum := sha256.Sum256([]byte(strings.Join([]string{run.RunID, run.Status, run.ErrorCode, run.ProposedTerminalStatus}, "\x00")))
		snapshot.Epoch = strings.TrimSpace(snapshot.Epoch) + ":ledger-" + hex.EncodeToString(sum[:8])
	}
	return snapshot, false, nil
}

// liveCursorAt reports that the stored live snapshot is still at cursor, read
// without loading the snapshot. A failed read answers no, which sends the
// caller to the full read that reports the failure.
func (m *Manager) liveCursorAt(ctx context.Context, key Key, cursor Cursor) bool {
	stored, ok, err := m.backend.LoadCursor(ctx, key)
	return err == nil && ok && stored == cursor
}

func (m *Manager) liveSnapshot(ctx context.Context, botID, sessionID string) (Snapshot, error) {
	key := Key{BotID: strings.TrimSpace(botID), SessionID: strings.TrimSpace(sessionID)}
	snapshot, ok, err := m.backend.Load(ctx, key)
	if err != nil {
		return Snapshot{}, err
	}
	if !ok || strings.TrimSpace(snapshot.Epoch) == "" {
		now, nowErr := m.backend.Now(ctx)
		if nowErr != nil {
			return Snapshot{}, fmt.Errorf("load runtime backend time: %w", nowErr)
		}
		epoch := m.newEpoch()
		snapshot, _, err = m.backend.Update(ctx, key, func(snapshot Snapshot, ok bool) (Snapshot, bool, error) {
			if ok && strings.TrimSpace(snapshot.Epoch) != "" {
				return snapshot, false, nil
			}
			if !ok {
				snapshot = EmptySnapshot(key.BotID, key.SessionID)
			}
			snapshot.BotID = key.BotID
			snapshot.SessionID = key.SessionID
			snapshot.Epoch = epoch
			snapshot.UpdatedAt = now
			return snapshot, true, nil
		})
		if err != nil {
			return Snapshot{}, err
		}
	}
	// Durable runtimes have one terminal authority: the ledger/reaper protocol.
	// A read-side expiry must not publish lost or delete the run ref before
	// the reaper reconciles an already-committed finishing proposal.
	if m.distributed != nil && m.runs == nil {
		now, err := m.backend.Now(ctx)
		if err != nil {
			return Snapshot{}, fmt.Errorf("load runtime backend time: %w", err)
		}
		if !m.leaseExpired(snapshot.CurrentRunView, now) {
			return snapshot, nil
		}
		lostRef := runRefForRun(snapshot.BotID, snapshot.SessionID, snapshot.CurrentRunView)
		updated, changed, err := m.updateAndPublish(ctx, key, lostRef.RunID, func(current Snapshot, ok bool) (Snapshot, bool, error) {
			if !ok {
				return current, false, nil
			}
			if !m.markLostIfExpired(&current, now) {
				return current, false, nil
			}
			return current, true, nil
		}, func(snapshot Snapshot) RuntimeDelta {
			return runtimeRunPatch(snapshot, true, true, true)
		})
		if err != nil {
			return Snapshot{}, err
		}
		snapshot = updated
		if changed && lostRef.RunID != "" {
			_, _ = m.distributed.DeleteRunRef(context.WithoutCancel(ctx), lostRef)
			lostHandle := RunHandle{BotID: lostRef.BotID, SessionID: lostRef.SessionID, RunID: lostRef.RunID, Generation: lostRef.Generation}
			if ctrl := m.localControlForHandle(lostHandle); ctrl != nil {
				m.cancelRunControl(ctrl)
			}
		}
	}
	return snapshot, nil
}

// hydrateSnapshotFromLedger answers SR-OBS-001 in the one case the live backend
// cannot: it no longer holds the run. A replaced backend takes the projection a
// reconnecting client would have read with it, and that is exactly when the
// client most needs the authoritative answer — a run whose owner is gone must
// report `lost`, not appear never to have existed.
//
// PostgreSQL can prove the run's identity, its turn and its durable state, and
// this returns that and nothing more. The streamed text is genuinely gone,
// which is what makes `lost` honest rather than a pretence of resumption.
//
// Nothing is written back. The live projection is derived state, and re-seeding
// it would put a run back into the structure other reads treat as live — the
// snapshot would stop being a report and start being a claim.
func (m *Manager) hydrateSnapshotFromLedger(ctx context.Context, snapshot Snapshot) Snapshot {
	if m.runs == nil || snapshot.CurrentRunView != nil {
		return snapshot
	}
	sessionID := strings.TrimSpace(snapshot.SessionID)
	if sessionID == "" {
		return snapshot
	}
	run, err := m.runs.LatestRun(ctx, sessionID)
	if err != nil {
		// A session that never ran is the ordinary case, not a failure.
		if !errors.Is(err, ledger.ErrRunNotFound) {
			m.logger.WarnContext(ctx, "hydrate runtime snapshot from ledger failed",
				slog.Any("error", err),
				slog.String("session_id", sessionID))
		}
		return snapshot
	}
	snapshot.CurrentRunView = &CurrentRunView{
		RunID:        run.RunID,
		TurnID:       run.TurnID,
		TurnPosition: run.TurnPosition,
		InvocationID: run.InvocationID,
		Generation:   run.LiveGeneration,
		FencingToken: run.FencingToken,
		Status:       liveRunStatus(run.State),
		OwnerID:      run.OwnerID,
		StartedAt:    run.CreatedAt,
		UpdatedAt:    run.UpdatedAt,
		ErrorCode:    strings.TrimSpace(run.ErrorCode),
	}
	if run.State == ledger.StateFinishing {
		snapshot.CurrentRunView.ProposedTerminalStatus = liveRunStatus(run.ProposedState)
		if !run.FinishProposedAt.IsZero() {
			proposedAt := run.FinishProposedAt
			snapshot.CurrentRunView.FinishProposedAt = &proposedAt
		}
	}
	return snapshot
}

// liveRunStatus maps a durable state back to the live vocabulary. It is the
// inverse of terminalLedgerState over the states that survive the round trip;
// `admitting` and `aborting` do not, because they are transitions an owner
// passes through and the ledger never records them.
func liveRunStatus(state ledger.State) string {
	switch state {
	case ledger.StateAccepted:
		return RunStatusAdmitting
	case ledger.StateRunning:
		return RunStatusRunning
	case ledger.StateWaitingDecision:
		return RunStatusWaitingDecision
	case ledger.StateFinishing:
		return RunStatusFinishing
	case ledger.StateAborted:
		return RunStatusAborted
	case ledger.StateFailed:
		return RunStatusErrored
	case ledger.StateLost:
		return RunStatusLost
	default:
		return RunStatusCompleted
	}
}

func (m *Manager) Subscribe(ctx context.Context, botID, sessionID string) (Subscription, error) {
	if m == nil || m.backend == nil {
		ch := make(chan Event)
		close(ch)
		return Subscription{C: ch, Close: func() {}}, nil
	}
	key := Key{BotID: strings.TrimSpace(botID), SessionID: strings.TrimSpace(sessionID)}
	subCtx, cancel := context.WithCancel(ctx)
	backendSub, err := m.backend.Subscribe(subCtx, key)
	if err != nil {
		cancel()
		return Subscription{}, err
	}
	baseline, baselineLive, err := m.subscriberSnapshot(subCtx, key.BotID, key.SessionID)
	if err != nil {
		backendSub.Close()
		cancel()
		return Subscription{}, err
	}

	out := make(chan Event, 64)
	out <- Event{
		Type:      EventRuntimeSnapshot,
		BotID:     key.BotID,
		SessionID: key.SessionID,
		Epoch:     baseline.Epoch,
		Seq:       baseline.Seq,
		Snapshot:  &baseline,
	}
	m.subscriptionsMu.Lock()
	if m.subscriptionsClosed || m.isClosed() {
		m.subscriptionsMu.Unlock()
		backendSub.Close()
		cancel()
		return Subscription{}, ErrManagerClosed
	}
	m.subscriptionsWG.Add(1)
	m.subscriptionsMu.Unlock()
	done := make(chan struct{})
	go func() {
		defer m.subscriptionsWG.Done()
		defer close(done)
		defer close(out)
		defer backendSub.Close()
		send := func(event Event) bool {
			select {
			case out <- event:
				return true
			case <-m.closeCh:
				return false
			case <-subCtx.Done():
				return false
			}
		}
		reconcileInterval := 2 * time.Second
		if m.distributed != nil {
			reconcileInterval = runtimeReconcileInterval(m.ownerLeaseTTL)
		}
		ticker := time.NewTicker(reconcileInterval)
		defer ticker.Stop()
		lastEpoch := baseline.Epoch
		lastSeq := baseline.Seq
		// lastLive reports that lastEpoch and lastSeq name a live snapshot,
		// which lets the periodic reconcile ask only whether the stored cursor
		// moved instead of loading the whole run view, finished runs included.
		// Read-side lease expiry (a distributed backend without a ledger)
		// happens on the full read, so it keeps that read.
		lastLive := baselineLive && (m.distributed == nil || m.runs != nil)
		terminalDrop := func(message string) {
			_ = send(Event{
				Type:      EventRuntimeDropped,
				BotID:     key.BotID,
				SessionID: key.SessionID,
				Epoch:     lastEpoch,
				Seq:       lastSeq,
				Message:   message,
			})
		}
		unreadable := false
		reconcile := func(observedEpoch string, observedSeq int64, reason string) bool {
			snapshot, live, err := m.subscriberSnapshot(subCtx, key.BotID, key.SessionID)
			if err != nil {
				if subCtx.Err() != nil {
					return false
				}
				// The subscription stays and the next reconcile reads again. A
				// client sent away to subscribe again can be refused, as for a
				// session deleted meanwhile, and would keep what it shows.
				if !unreadable {
					result := errlog.Event(ctx, "session_runtime.subscription", errs.WrapDependency(err, "reconcile runtime subscription",
						slog.String("session_id", key.SessionID), slog.String("reason", reason)), errlog.Options{})
					m.logger.LogAttrs(ctx, result.Level, "reconcile runtime subscription failed", result.Attrs()...)
				}
				unreadable = true
				return true
			}
			unreadable = false
			lastLive = live && (m.distributed == nil || m.runs != nil)
			snapshotEpoch := strings.TrimSpace(snapshot.Epoch)
			observedEpoch = strings.TrimSpace(observedEpoch)
			if snapshotEpoch == "" {
				terminalDrop(reason + ": snapshot is missing epoch")
				return false
			}
			if observedEpoch != "" && snapshotEpoch == observedEpoch && snapshot.Seq < observedSeq {
				terminalDrop(reason + ": snapshot is behind observed event")
				return false
			}
			if snapshotEpoch == lastEpoch && snapshot.Seq < lastSeq {
				terminalDrop(reason + ": snapshot sequence regressed")
				return false
			}
			if snapshotEpoch == lastEpoch && snapshot.Seq == lastSeq {
				return true
			}
			lastEpoch = snapshotEpoch
			lastSeq = snapshot.Seq
			return send(Event{
				Type:      EventRuntimeSnapshot,
				BotID:     key.BotID,
				SessionID: key.SessionID,
				Epoch:     snapshotEpoch,
				Seq:       snapshot.Seq,
				Snapshot:  &snapshot,
			})
		}
		events := backendSub.C
		for {
			select {
			case <-m.closeCh:
				return
			case <-subCtx.Done():
				return
			case event, ok := <-events:
				if !ok {
					if subCtx.Err() == nil {
						terminalDrop("runtime backend subscription closed")
					}
					return
				}
				if event.Type == EventRuntimeDropped {
					if !reconcile(runtimeEventEpoch(event), event.Seq, strings.TrimSpace(event.Message)) {
						return
					}
					continue
				}
				if event.Type != EventRuntimeDelta || event.Delta == nil {
					if !reconcile(runtimeEventEpoch(event), event.Seq, "invalid runtime backend event") {
						return
					}
					continue
				}
				eventEpoch := runtimeEventEpoch(event)
				if lastEpoch != "" && eventEpoch == "" {
					if !reconcile(lastEpoch, event.Seq, "runtime event is missing epoch") {
						return
					}
					continue
				}
				if lastEpoch != "" && eventEpoch != "" && eventEpoch != lastEpoch {
					if !reconcile(eventEpoch, event.Seq, "runtime epoch changed") {
						return
					}
					continue
				}
				if eventEpoch == lastEpoch && event.Seq <= lastSeq {
					continue
				}
				if eventEpoch == lastEpoch && event.Seq != lastSeq+1 {
					if !reconcile(eventEpoch, event.Seq, "runtime delta sequence gap") {
						return
					}
					continue
				}
				if eventEpoch != "" {
					lastEpoch = eventEpoch
					lastLive = m.distributed == nil || m.runs != nil
				}
				if event.Seq > 0 {
					lastSeq = event.Seq
				}
				if !send(event) {
					return
				}
			case <-ticker.C:
				if lastLive && m.liveCursorAt(subCtx, key, Cursor{Epoch: lastEpoch, Seq: lastSeq}) {
					continue
				}
				if !reconcile("", 0, "periodic runtime reconciliation") {
					return
				}
			}
		}
	}()
	var closeOnce sync.Once
	return Subscription{
		C: out,
		Close: func() {
			closeOnce.Do(func() {
				cancel()
				<-done
			})
		},
	}, nil
}

func (m *Manager) updateAndPublish(ctx context.Context, key Key, runID string, update SnapshotUpdate, buildDelta func(Snapshot) RuntimeDelta) (Snapshot, bool, error) {
	snapshot, changed, err := m.backend.Update(ctx, key, update)
	if err != nil || !changed {
		return snapshot, changed, err
	}
	delta := RuntimeDelta{}
	if buildDelta != nil {
		delta = buildDelta(snapshot)
	}
	if err := m.publishRuntimeDelta(ctx, snapshot, runID, delta); err != nil {
		m.logger.WarnContext(ctx, "publish runtime delta failed; subscribers will reconcile from snapshot", slog.Any("error", err), slog.String("run_id", runID))
	}
	return snapshot, true, nil
}

// updateActiveAndPublish commits one transition of an active run. On the
// run's owner it first commits the output the run is holding, so a transition
// never overtakes output that preceded it.
func (m *Manager) updateActiveAndPublish(ctx context.Context, handle RunHandle, update ActiveRunUpdate, buildDelta func(Snapshot) RuntimeDelta) (Snapshot, bool, error) {
	if ctrl := m.localControlForHandle(handle); ctrl != nil {
		ctrl.output.mu.Lock()
		defer ctrl.output.mu.Unlock()
		if err := m.flushRunOutputLocked(ctx, ctrl); err != nil {
			return Snapshot{}, false, err
		}
	}
	return m.commitActiveUpdate(ctx, handle, update, buildDelta)
}

func (m *Manager) commitActiveUpdate(ctx context.Context, handle RunHandle, update ActiveRunUpdate, buildDelta func(Snapshot) RuntimeDelta) (Snapshot, bool, error) {
	handle = handle.normalized()
	if !handle.valid() {
		return Snapshot{}, false, ErrRunOwnershipLost
	}
	key := handle.key()
	runID := handle.RunID
	var snapshot Snapshot
	var changed bool
	var err error
	if m.distributed != nil {
		snapshot, changed, err = m.distributed.UpdateActiveRun(ctx, key, runID, handle.Generation, update)
	} else {
		snapshot, changed, err = m.backend.Update(ctx, key, func(snapshot Snapshot, ok bool) (Snapshot, bool, error) {
			if !ok || !runMatchesHandle(snapshot.CurrentRunView, handle) || !isActiveRunStatus(snapshot.CurrentRunView.Status) {
				return snapshot, false, ErrRunOwnershipLost
			}
			now, nowErr := m.backend.Now(ctx)
			if nowErr != nil {
				return snapshot, false, nowErr
			}
			return update(snapshot, now)
		})
	}
	if err != nil || !changed {
		return snapshot, changed, err
	}
	delta := RuntimeDelta{}
	if buildDelta != nil {
		delta = buildDelta(snapshot)
	}
	if err := m.publishRuntimeDelta(ctx, snapshot, runID, delta); err != nil {
		m.logger.WarnContext(ctx, "publish runtime delta failed; subscribers will reconcile from snapshot", slog.Any("error", err), slog.String("run_id", runID))
	}
	return snapshot, true, nil
}

func (m *Manager) releaseActiveAndPublish(ctx context.Context, handle RunHandle, update ActiveRunUpdate, buildDelta func(Snapshot) RuntimeDelta) (Snapshot, bool, error) {
	handle = handle.normalized()
	if m.distributed == nil {
		return m.updateActiveAndPublish(ctx, handle, update, buildDelta)
	}
	if !handle.valid() {
		return Snapshot{}, false, ErrRunOwnershipLost
	}
	if ctrl := m.localControlForHandle(handle); ctrl != nil {
		ctrl.output.mu.Lock()
		defer ctrl.output.mu.Unlock()
		if err := m.flushRunOutputLocked(ctx, ctrl); err != nil {
			return Snapshot{}, false, err
		}
	}
	ref := RunRef{
		BotID: handle.BotID, SessionID: handle.SessionID, RunID: handle.RunID,
		OwnerID: m.ownerID, Generation: handle.Generation,
	}
	snapshot, changed, err := m.distributed.ReleaseRun(ctx, handle.key(), ref, update)
	if err != nil || !changed {
		return snapshot, changed, err
	}
	delta := RuntimeDelta{}
	if buildDelta != nil {
		delta = buildDelta(snapshot)
	}
	if err := m.publishRuntimeDelta(ctx, snapshot, handle.RunID, delta); err != nil {
		m.logger.WarnContext(ctx, "publish runtime release delta failed; subscribers will reconcile from snapshot", slog.Any("error", err), slog.String("run_id", handle.RunID))
	}
	return snapshot, true, nil
}

// reserveLiveRun claims the session's live slot for a run this manager owns.
// Admission and parked-decision recovery share it, so a recovered run is
// reserved exactly as an admitted one: a lease reference on a distributed
// backend, and behind the history-reset gate on a memory backend.
func (m *Manager) reserveLiveRun(ctx context.Context, key Key, ref RunRef, claim SnapshotUpdate) (Snapshot, bool, error) {
	if m.distributed != nil {
		return m.distributed.StartRun(ctx, key, ref, claim)
	}
	if gated, ok := m.backend.(historyResetStartBackend); ok {
		return gated.StartRunIfNoHistoryReset(ctx, key, claim)
	}
	return m.backend.Update(ctx, key, claim)
}

func (m *Manager) runOwnerMatches(run *CurrentRunView) bool {
	if run == nil {
		return false
	}
	if m.distributed == nil {
		return strings.TrimSpace(run.OwnerID) == "" && run.OwnerLeaseExpiresAt == nil
	}
	return strings.TrimSpace(run.OwnerID) == m.ownerID
}

func (m *Manager) publishRuntimeDelta(ctx context.Context, snapshot Snapshot, runID string, delta RuntimeDelta) error {
	eventRunID := strings.TrimSpace(runID)
	if eventRunID == "" && snapshot.CurrentRunView != nil {
		eventRunID = snapshot.CurrentRunView.RunID
	}
	// No defensive clone here: both backends isolate on publish (memory clones
	// the event once for its subscribers, redis marshals it immediately).
	updatedAt := snapshot.UpdatedAt
	return m.backend.Publish(ctx, Event{
		Type:      EventRuntimeDelta,
		BotID:     snapshot.BotID,
		SessionID: snapshot.SessionID,
		Epoch:     snapshot.Epoch,
		RunID:     eventRunID,
		Seq:       snapshot.Seq,
		UpdatedAt: &updatedAt,
		Delta:     &delta,
	})
}
