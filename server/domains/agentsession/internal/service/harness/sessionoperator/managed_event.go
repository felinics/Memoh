package sessionoperator

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"maps"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/eventbus"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

const (
	awaitEventHit                 = "event"
	managedEventAwaitPollInterval = 2 * time.Second
	// A lagging completion event usually catches up within a relay pass, and no signal announces it.
	managedEventRetryInterval   = 200 * time.Millisecond
	managedEventLastLookTimeout = time.Second
	managedEventCleanupTimeout  = time.Second
	managedEventMaxMessageRunes = 120
)

type managedEventAwaitReceipt struct {
	Status         string         `json:"status"`
	Timestamp      time.Time      `json:"timestamp"`
	Events         []string       `json:"events,omitzero"`
	EventID        string         `json:"event_id,omitzero"`
	OccurredAt     *time.Time     `json:"occurred_at,omitzero"`
	Payload        jsontext.Value `json:"payload,omitzero"`
	PendingCount   int            `json:"pending_count,omitzero"`
	TimeoutSeconds int64          `json:"timeout_seconds,omitzero"`
	Message        string         `json:"message,omitzero"`
}

type managedAwait struct {
	key               store.TurnKey
	waitKey           domain.EventWaitKey
	eventIDs          []string
	busIDs            []string
	parsedEvents      []eventbuspub.DynamicEventID
	timeoutSec        int64
	deadline          time.Time
	message           string
	registered        bool
	attemptedRegister bool
	inspect           func(context.Context) (managedEventAwaitReceipt, error)
	// An admitted wait keeps its original queue cutoff across polls.
	watermarks eventbus.CompletionWatermarks
}

func (s *Operator) managedEventAwait(
	ctx context.Context,
	caller op.ManagedAskCaller,
	view managedAskView,
	req op.ManagedRequest,
) ([]byte, error) {
	timeoutSec, parsedEvents, eventIDs, err := parseManagedEventAwaitArgs(req)
	if err != nil {
		return nil, err
	}
	if authErr := s.authorizeManagedEventAwait(ctx, caller.TenantID, view.session.ID, parsedEvents); authErr != nil {
		return nil, authErr
	}
	if receipt, stopErr := s.inspectStops(ctx, caller.TenantID, parsedEvents, eventIDs, req.Message); stopErr != nil {
		return nil, stopErr
	} else if receipt.Status != "" {
		return json.Marshal(receipt)
	}
	wait := managedAwait{
		key: store.TurnKey{TenantID: caller.TenantID, SessionID: view.session.ID},
		waitKey: domain.EventWaitKey{
			TenantID: caller.TenantID, SessionID: view.session.ID, InstanceID: domain.NewManagedAwaitInstanceID(),
		},
		eventIDs: eventIDs, busIDs: nonTurnIDs(parsedEvents), parsedEvents: parsedEvents,
		timeoutSec: timeoutSec, message: strings.TrimSpace(req.Message),
		inspect: func(checkCtx context.Context) (managedEventAwaitReceipt, error) {
			if _, checkErr := s.readManagedAsk(checkCtx, caller, nil, &view.session.RevertClock); checkErr != nil {
				return managedEventAwaitReceipt{}, checkErr
			}
			return s.inspectStops(checkCtx, caller.TenantID, parsedEvents, eventIDs, req.Message)
		},
	}
	if timeoutSec > 0 {
		wait.deadline = s.currentTime().UTC().Add(time.Duration(timeoutSec) * time.Second)
	}
	ctrlSub, stateSub, err := s.subscribeManagedAwait(ctx, wait.key)
	if err != nil {
		return nil, err
	}
	defer turncontrol.CloseSubscription(ctx, s.logger, ctrlSub)
	defer turncontrol.CloseSubscription(ctx, s.logger, stateSub)
	defer func() {
		// The listener sweep removes what a skipped or interrupted cleanup leaves behind.
		if (wait.registered || wait.attemptedRegister) && len(wait.busIDs) > 0 {
			s.cleanupManagedAwaitListeners(ctx, wait.waitKey, wait.busIDs)
		}
	}()
	return s.waitManagedEventLoop(ctx, &wait, ctrlSub, stateSub)
}

func (s *Operator) managedCompletionStore() *store.Store {
	if s.completionStore != nil {
		return s.completionStore
	}
	if s.events != nil && s.events.DynamicEnabled() {
		return s.store
	}
	return nil
}

func managedProjectionBehindError() error {
	return apperr.Wrap(store.ErrProjectionBehind, apperr.KindDependency, public.CodeStoreFailed, "completion event projection lags behind primary watermark")
}

func (s *Operator) managedRetryBackoff(deadline time.Time) time.Duration {
	if deadline.IsZero() {
		return managedEventRetryInterval
	}
	remaining := deadline.Sub(s.currentTime().UTC())
	if remaining <= 0 {
		return 0
	}
	return min(managedEventRetryInterval, remaining)
}

// readManagedWatermarks reads the target queues and watermarks again on every attempt, because both
// can move while the event projection catches up. It takes no row lock.
func (s *Operator) readManagedWatermarks(ctx context.Context, wait *managedAwait) (eventbus.CompletionWatermarks, error) {
	queues, err := eventbus.InspectCompletionQueues(ctx, s.turns, wait.key.TenantID, wait.busIDs)
	if err != nil {
		return eventbus.CompletionWatermarks{}, controlError(err)
	}
	marks, err := eventbus.ReadCompletionWatermarks(ctx, s.pool, s.managedCompletionStore(), wait.key.TenantID, wait.busIDs, queues)
	if err != nil {
		return eventbus.CompletionWatermarks{}, err
	}
	wait.keepCutoffs(marks)
	return marks, nil
}

// Queue withdrawal must not make a previously excluded answer visible.
// Blocking is temporary, but the sequence cutoff belongs to the whole wait.
func (w *managedAwait) keepCutoffs(marks eventbus.CompletionWatermarks) {
	for id, previous := range w.watermarks.AfterSeq {
		marks.AfterSeq[id] = max(previous, marks.AfterSeq[id])
	}
	w.watermarks.AfterSeq = marks.AfterSeq
}

// A database lock must not consume the command's deadline or delay a caller
// interruption. When checking targets individually, leave time for later IDs.
func managedEventAttempt(ctx context.Context, remaining int) (context.Context, context.CancelFunc) {
	budget := managedEventRetryInterval
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(deadline)/time.Duration(remaining))
	}
	return context.WithTimeout(ctx, budget)
}

func managedEventTimedOut(attempt context.Context, err error) bool {
	return err != nil && (errors.Is(attempt.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded))
}

func managedEventReadError(attempt context.Context, err error) error {
	if managedEventTimedOut(attempt, err) {
		return store.ErrProjectionBehind
	}
	return err
}

func (s *Operator) readManagedAwait(ctx context.Context, wait *managedAwait) (domain.EventResolution, error) {
	if wait.registered {
		return s.resolveManagedEvents(ctx, wait, wait.watermarks)
	}
	marks, err := s.readManagedWatermarks(ctx, wait)
	if err != nil {
		return domain.EventResolution{}, err
	}
	if !wait.deadline.IsZero() && marks.Ready() {
		return s.resolveManagedEvents(ctx, wait, marks)
	}
	// A ready sibling takes precedence over a publication that may need a session lock.
	if res, readErr := s.inspectReadyEvents(ctx, wait, marks); res.Occurred || readErr != nil && !errors.Is(readErr, store.ErrProjectionBehind) {
		return res, readErr
	}
	attempt, cancel := managedEventAttempt(ctx, 1)
	defer cancel()
	err = eventbus.ReconcileCompletionWatermarks(attempt, s.pool, s.managedCompletionStore(), wait.key.TenantID, marks)
	return domain.EventResolution{}, managedEventReadError(attempt, err)
}

// Prefer a single ordered snapshot. A busy row or a missing projection in
// that snapshot must not hide an independently readable result.
func (s *Operator) resolveManagedEvents(ctx context.Context, wait *managedAwait, marks eventbus.CompletionWatermarks) (domain.EventResolution, error) {
	attempt, cancel := managedEventAttempt(ctx, 1)
	defer cancel()
	var res domain.EventResolution
	var err error
	if wait.registered {
		res, err = s.events.InspectForTimeout(attempt, eventbus.InspectForTimeoutRequest{
			Wait: wait.waitKey, EventIDs: wait.busIDs,
			CompletionMinSeq: marks.MinSeq, CompletionAfterSeq: marks.AfterSeq,
		})
	} else {
		wait.attemptedRegister = true
		res, err = s.events.RegisterAndRead(attempt, eventbus.RegisterAndReadRequest{
			Wait: wait.waitKey, EventIDs: wait.busIDs,
			// Keep the listener through the final bounded inspection at the deadline.
			TimeoutAt:        wait.deadline.Add(managedEventLastLookTimeout),
			CompletionMinSeq: marks.MinSeq, CompletionAfterSeq: marks.AfterSeq,
		})
		if err == nil {
			wait.registered, wait.watermarks = true, marks
		}
	}
	err = managedEventReadError(attempt, err)
	if !errors.Is(err, store.ErrProjectionBehind) || len(wait.busIDs) == 1 || ctx.Err() != nil {
		return res, err
	}
	ready, readErr := s.inspectReadyEvents(ctx, wait, marks)
	if ready.Occurred || readErr != nil || wait.registered {
		return ready, readErr
	}
	// No individual read installed a listener. Retry the full registration.
	return domain.EventResolution{}, err
}

// inspectReadyEvents checks each eligible target in argument order without registering.
func (s *Operator) inspectReadyEvents(ctx context.Context, wait *managedAwait, marks eventbus.CompletionWatermarks) (domain.EventResolution, error) {
	ctx, cancel := context.WithTimeout(ctx, managedEventRetryInterval)
	defer cancel()
	behind := false
	for i, id := range wait.busIDs {
		// An open predecessor prevents a new registration. Existing
		// listeners still need to check the committed sequence below it.
		if marks.Blocked[id] {
			if !wait.registered {
				continue
			}
		} else if _, lagging := marks.Lagging[id]; lagging {
			behind = true
			continue
		}
		attempt, stop := managedEventAttempt(ctx, len(wait.busIDs)-i)
		res, err := s.events.InspectForTimeout(attempt, eventbus.InspectForTimeoutRequest{
			Wait:               wait.waitKey,
			EventIDs:           []string{id},
			CompletionMinSeq:   map[string]int64{id: marks.MinSeq[id]},
			CompletionAfterSeq: marks.AfterSeq,
		})
		err = managedEventReadError(attempt, err)
		stop()
		if errors.Is(err, store.ErrProjectionBehind) {
			behind = true
			continue
		}
		if err != nil || res.Occurred {
			return res, err
		}
	}
	if behind {
		return domain.EventResolution{}, store.ErrProjectionBehind
	}
	return domain.EventResolution{}, nil
}

func (s *Operator) inspectManagedDeadline(ctx context.Context, wait *managedAwait) (domain.EventResolution, error) {
	if !wait.registered {
		marks, err := s.readManagedWatermarks(ctx, wait)
		if err != nil {
			return domain.EventResolution{}, err
		}
		return s.inspectReadyEvents(ctx, wait, marks)
	}

	// A listener can own a frozen answer even when a later answer has not
	// reached the events database. Honor it before checking for absence.
	if res, err := s.resolveManagedEvents(ctx, wait, wait.watermarks); err != nil || res.Occurred {
		return res, err
	}
	// Keep the original queue cutoff even after a sweep. An empty queue
	// snapshot distinguishes an open answer from an unpublished close.
	marks, err := eventbus.ReadCompletionWatermarks(ctx, s.pool, s.managedCompletionStore(), wait.key.TenantID, wait.busIDs, map[string]store.TurnSnapshot{})
	if err != nil {
		return domain.EventResolution{}, err
	}
	if len(marks.Lagging) == 0 && maps.Equal(marks.MinSeq, wait.watermarks.MinSeq) {
		// The locked snapshot already proved absence at the current watermark.
		return domain.EventResolution{}, nil
	}
	marks.AfterSeq = wait.watermarks.AfterSeq
	return s.inspectReadyEvents(ctx, wait, marks)
}

func parseManagedEventAwaitArgs(req op.ManagedRequest) (int64, []eventbuspub.DynamicEventID, []string, error) {
	var seconds int64
	if req.Timeout != nil {
		seconds = *req.Timeout
	}
	if (req.Timeout != nil || len(req.Events) == 0) && (seconds < domain.MinAwaitTimeoutSeconds || seconds > domain.MaxAwaitTimeoutSeconds) {
		return 0, nil, nil, turncontrol.Invalid("timeout", apperr.ViolationMinValue, "timeout must be a positive integer in seconds")
	}
	if len(req.Events) > domain.MaxAwaitEventIDs {
		return 0, nil, nil, turncontrol.Invalid("events", apperr.ViolationMaxValue, "too many event identifiers")
	}
	if req.Message != "" {
		trimmed := strings.TrimSpace(req.Message)
		if trimmed == "" || strings.ContainsAny(req.Message, "\r\n") || utf8.RuneCountInString(trimmed) > managedEventMaxMessageRunes {
			return 0, nil, nil, turncontrol.Invalid("message", apperr.ViolationInvalidFormat, "message must be a single line within 120 characters")
		}
	}
	seen := make(map[string]struct{}, len(req.Events))
	parsed := make([]eventbuspub.DynamicEventID, 0, len(req.Events))
	ids := make([]string, 0, len(req.Events))
	for _, raw := range req.Events {
		id, err := eventbuspub.ParseDynamicEventID(raw)
		if err != nil {
			return 0, nil, nil, turncontrol.Invalid("events", apperr.ViolationInvalidFormat, "invalid canonical event identifier")
		}
		canon := id.String()
		if _, dup := seen[canon]; dup {
			continue
		}
		seen[canon] = struct{}{}
		parsed = append(parsed, id)
		ids = append(ids, canon)
	}
	return seconds, parsed, ids, nil
}

func (s *Operator) authorizeManagedEventAwait(
	ctx context.Context,
	tenantID uuid.UUID,
	sessionID public.SessionID,
	events []eventbuspub.DynamicEventID,
) error {
	if len(events) == 0 {
		return nil
	}
	if s.events == nil || !s.events.AcceptsNewDynamicWaits() {
		return apperr.New(apperr.KindPrecondition, public.CodeInvalidInput, "dynamic event waits are not enabled")
	}
	authFn := s.authorizeAwait
	if authFn == nil {
		authFn = func(_ context.Context, _ uuid.UUID, sid public.SessionID, evs []eventbuspub.DynamicEventID) error {
			return domain.DefaultAuthorizeAwaitEvents(sid, evs)
		}
	}
	if err := authFn(ctx, tenantID, sessionID, events); err != nil {
		if _, isVal := errors.AsType[*domain.AwaitValidationError](err); isVal || errors.Is(err, domain.ErrUnauthorizedAwaitEvent) {
			return managedAskDenied()
		}
		return err
	}
	return nil
}

func (s *Operator) subscribeManagedAwait(ctx context.Context, key store.TurnKey) (*redis.SignalSubscription, *redis.SignalSubscription, error) {
	ctrlSub, err := s.turns.SubscribeControl(ctx, key)
	if err != nil {
		return nil, nil, controlError(err)
	}
	stateSub, err := s.turns.SubscribeState(ctx, key)
	if err != nil {
		turncontrol.CloseSubscription(ctx, s.logger, ctrlSub)
		return nil, nil, controlError(err)
	}
	return ctrlSub, stateSub, nil
}

func (s *Operator) managedWaitContext(ctx context.Context, deadline time.Time) (context.Context, time.Time, bool, context.CancelFunc) {
	if deadline.IsZero() {
		return ctx, time.Time{}, false, func() {}
	}
	waitCtx, cancel := context.WithTimeout(ctx, max(0, deadline.Sub(s.currentTime())))
	expiry, _ := waitCtx.Deadline()
	return waitCtx, expiry, true, cancel
}

// waitManagedEventLoop registers the wait and polls it until an event, an interruption or the deadline.
// While the event projection lags, it retries with backoff instead of failing the command. Every read
// before the deadline ends with it, even one that waits for a row lock.
func (s *Operator) waitManagedEventLoop(ctx context.Context, wait *managedAwait, ctrlSub, stateSub *redis.SignalSubscription) ([]byte, error) {
	wake, errCh, stopPumps := startAwaitSignalPumps(ctx, ctrlSub, stateSub)
	defer stopPumps()

	waitCtx, expiry, hasDeadline, cancel := s.managedWaitContext(ctx, wait.deadline)
	defer cancel()

	retry := s.managedRetryBackoff(wait.deadline)
	for {
		receipt, ready, err := s.pollManagedAwait(waitCtx, wait)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if ready {
			return json.Marshal(receipt)
		}
		// Redis sets the deadline on its connection, so a read can fail with it before waitCtx expires.
		if hasDeadline && !time.Now().Before(expiry) {
			return s.finishManagedAwait(ctx, wait)
		}
		lagging := errors.Is(err, store.ErrProjectionBehind)
		if err != nil && !lagging {
			return nil, err
		}
		delay := managedEventAwaitPollInterval
		if lagging {
			delay, retry = retry, min(2*retry, managedEventAwaitPollInterval)
		}
		select {
		case <-waitCtx.Done():
			if hasDeadline && ctx.Err() == nil {
				return s.finishManagedAwait(ctx, wait)
			}
			return nil, ctx.Err()
		case subErr := <-errCh:
			return nil, controlError(subErr)
		case <-wake:
		case <-time.After(delay):
		}
	}
}

// Even a poll interrupted by the deadline gets one bounded, read-only
// check for a ready sibling and any caller interruption.
func (s *Operator) finishManagedAwait(ctx context.Context, wait *managedAwait) ([]byte, error) {
	look, cancel := context.WithTimeout(ctx, managedEventLastLookTimeout)
	defer cancel()
	if receipt, ready, inspectErr := s.inspectManagedStops(look, wait); inspectErr != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, inspectErr
	} else if ready {
		return json.Marshal(receipt)
	}
	var res domain.EventResolution
	var err error
	if len(wait.busIDs) > 0 {
		res, err = s.inspectManagedDeadline(look, wait)
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	err = managedEventReadError(look, err)
	uncertain := errors.Is(err, store.ErrProjectionBehind)
	if err != nil && !uncertain {
		return nil, err
	}
	controls, stop := managedEventAttempt(ctx, 1)
	defer stop()
	receipt, ready, controlErr := s.managedAwaitOutcome(controls, wait, res)
	if controlErr != nil {
		return nil, controlErr
	}
	if !ready && uncertain {
		return nil, managedProjectionBehindError()
	}
	if !ready {
		receipt = s.managedAwaitReceipt(wait, "timeout")
		receipt.TimeoutSeconds = wait.timeoutSec
	}
	return json.Marshal(receipt)
}

// pollManagedAwait checks for an interruption even when it returns store.ErrProjectionBehind, unless
// ctx has already ended.
func (s *Operator) pollManagedAwait(ctx context.Context, wait *managedAwait) (managedEventAwaitReceipt, bool, error) {
	if receipt, ready, err := s.inspectManagedStops(ctx, wait); err != nil || ready {
		return receipt, ready, err
	}
	var res domain.EventResolution
	var lag error
	if len(wait.busIDs) > 0 {
		res, lag = s.readManagedAwait(ctx, wait)
		if lag != nil && (ctx.Err() != nil || !errors.Is(lag, store.ErrProjectionBehind)) {
			return managedEventAwaitReceipt{}, false, lag
		}
	}
	receipt, ready, err := s.managedAwaitOutcome(ctx, wait, res)
	if err != nil || ready {
		return receipt, ready, err
	}
	return managedEventAwaitReceipt{}, false, lag
}

func (s *Operator) inspectManagedStops(ctx context.Context, wait *managedAwait) (managedEventAwaitReceipt, bool, error) {
	var (
		receipt managedEventAwaitReceipt
		err     error
	)
	if wait.inspect != nil {
		receipt, err = wait.inspect(ctx)
	} else {
		receipt, err = s.inspectStops(ctx, wait.key.TenantID, wait.parsedEvents, wait.eventIDs, wait.message)
	}
	return receipt, err == nil && receipt.Status != "", err
}

// managedAwaitOutcome prefers an event over an interruption.
func (s *Operator) managedAwaitOutcome(ctx context.Context, wait *managedAwait, res domain.EventResolution) (managedEventAwaitReceipt, bool, error) {
	if res.Occurred && res.Event != nil {
		receipt := s.managedAwaitReceipt(wait, awaitEventHit)
		receipt.EventID, receipt.OccurredAt, receipt.Payload = res.Event.EventID, res.Event.OccurredAt, res.Event.Payload
		return receipt, true, nil
	}
	return s.checkManagedAwaitControls(ctx, wait)
}

func startAwaitSignalPumps(ctx context.Context, subs ...*redis.SignalSubscription) (<-chan struct{}, <-chan error, func()) {
	loopCtx, cancelLoop := context.WithCancel(ctx)
	wake := make(chan struct{}, 1)
	errCh := make(chan error, len(subs))
	var wg sync.WaitGroup
	for _, sub := range subs {
		wg.Add(1)
		go func(s *redis.SignalSubscription) {
			defer wg.Done()
			pumpAwaitSignals(loopCtx, s, wake, errCh)
		}(sub)
	}
	return wake, errCh, func() {
		cancelLoop()
		wg.Wait()
	}
}

func pumpAwaitSignals(ctx context.Context, sub *redis.SignalSubscription, wake chan<- struct{}, errCh chan<- error) {
	for {
		if _, err := sub.Next(ctx); err != nil {
			if ctx.Err() == nil {
				select {
				case errCh <- err:
				default:
				}
			}
			return
		}
		_ = sub.Drain()
		select {
		case wake <- struct{}{}:
		default:
		}
	}
}

func (s *Operator) checkManagedAwaitControls(ctx context.Context, wait *managedAwait) (managedEventAwaitReceipt, bool, error) {
	snap, err := s.turns.Inspect(ctx, wait.key)
	if err != nil {
		return managedEventAwaitReceipt{}, false, controlError(err)
	}
	if snap.Cancel != nil {
		return s.managedAwaitReceipt(wait, "cancelled"), true, nil
	}
	if len(snap.Pending) > 0 {
		receipt := s.managedAwaitReceipt(wait, "steer")
		receipt.PendingCount = len(snap.Pending)
		return receipt, true, nil
	}
	return managedEventAwaitReceipt{}, false, nil
}

func (s *Operator) managedAwaitReceipt(wait *managedAwait, status string) managedEventAwaitReceipt {
	return managedEventAwaitReceipt{
		Status: status, Timestamp: s.currentTime().UTC(), Events: wait.eventIDs, Message: wait.message,
	}
}

func (s *Operator) cleanupManagedAwaitListeners(ctx context.Context, waitKey domain.EventWaitKey, eventIDs []string) {
	cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), managedEventCleanupTimeout)
	defer cancel()
	attempt, stop := managedEventAttempt(cleanCtx, 1)
	_, err := s.events.DeleteWaitListeners(attempt, waitKey, eventIDs)
	timedOut := managedEventTimedOut(attempt, err)
	stop()
	if len(eventIDs) == 1 || !timedOut {
		return
	}
	// A locked target can be swept later. Release the other listeners now.
	for i, id := range eventIDs {
		single, done := managedEventAttempt(cleanCtx, len(eventIDs)-i)
		_, _ = s.events.DeleteWaitListeners(single, waitKey, []string{id})
		done()
	}
}

func (s *Operator) currentTime() time.Time {
	if s != nil && s.now != nil {
		return s.now()
	}
	return time.Now()
}
