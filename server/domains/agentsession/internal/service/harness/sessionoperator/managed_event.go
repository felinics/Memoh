package sessionoperator

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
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
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

const (
	managedEventAwaitPollInterval = 2 * time.Second
	managedEventCleanupTimeout    = 5 * time.Second
	managedEventMaxMessageRunes   = 120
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
	deadline := s.currentTime().UTC().Add(time.Duration(timeoutSec) * time.Second)
	key := store.TurnKey{TenantID: caller.TenantID, SessionID: view.session.ID}
	waitKey := domain.EventWaitKey{
		TenantID: caller.TenantID, SessionID: view.session.ID, InstanceID: "cli_await_" + uuid.NewV7().String(),
	}
	ctrlSub, stateSub, err := s.subscribeManagedAwait(ctx, key)
	if err != nil {
		return nil, err
	}
	defer turncontrol.CloseSubscription(ctx, s.logger, ctrlSub)
	defer turncontrol.CloseSubscription(ctx, s.logger, stateSub)

	completionMinSeq, err := s.loadManagedCompletionMinSeq(ctx, caller.TenantID, parsedEvents)
	if err != nil {
		return nil, err
	}
	if len(eventIDs) > 0 {
		receipt, occurred, regErr := s.registerManagedAwait(ctx, waitKey, eventIDs, completionMinSeq, deadline, req.Message)
		if regErr != nil || occurred {
			return marshalEventAwaitReceiptIfReady(receipt, occurred, regErr)
		}
		defer s.cleanupManagedAwaitListeners(ctx, waitKey, eventIDs)
	}
	if receipt, ready, checkErr := s.checkManagedAwaitControls(ctx, key, eventIDs, req.Message); checkErr != nil {
		return nil, checkErr
	} else if ready {
		return marshalEventAwaitReceipt(receipt)
	}
	return s.waitManagedEventLoop(ctx, key, waitKey, eventIDs, completionMinSeq, timeoutSec, deadline, req.Message, ctrlSub, stateSub)
}

func (s *Operator) registerManagedAwait(
	ctx context.Context,
	waitKey domain.EventWaitKey,
	eventIDs []string,
	completionMinSeq map[string]int64,
	deadline time.Time,
	message string,
) (managedEventAwaitReceipt, bool, error) {
	res, err := s.events.RegisterAndRead(ctx, eventbus.RegisterAndReadRequest{
		Wait:             waitKey,
		EventIDs:         eventIDs,
		CompletionMinSeq: completionMinSeq,
		TimeoutAt:        deadline,
	})
	if err != nil {
		return managedEventAwaitReceipt{}, false, err
	}
	if res.Occurred && res.Event != nil {
		return managedEventAwaitReceipt{
			Status:     "event",
			Timestamp:  s.currentTime().UTC(),
			Events:     eventIDs,
			EventID:    res.Event.EventID,
			OccurredAt: res.Event.OccurredAt,
			Payload:    res.Event.Payload,
			Message:    strings.TrimSpace(message),
		}, true, nil
	}
	return managedEventAwaitReceipt{}, false, nil
}

func marshalEventAwaitReceiptIfReady(receipt managedEventAwaitReceipt, ready bool, err error) ([]byte, error) {
	if err != nil || !ready {
		return nil, err
	}
	return marshalEventAwaitReceipt(receipt)
}

func parseManagedEventAwaitArgs(req op.ManagedRequest) (int64, []eventbuspub.DynamicEventID, []string, error) {
	if req.Timeout == nil || *req.Timeout < domain.MinAwaitTimeoutSeconds || *req.Timeout > domain.MaxAwaitTimeoutSeconds {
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
	return *req.Timeout, parsed, ids, nil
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

func (s *Operator) waitManagedEventLoop(
	ctx context.Context,
	key store.TurnKey,
	waitKey domain.EventWaitKey,
	eventIDs []string,
	completionMinSeq map[string]int64,
	timeoutSec int64,
	deadline time.Time,
	message string,
	ctrlSub, stateSub *redis.SignalSubscription,
) ([]byte, error) {
	wake, errCh, stopPumps := startAwaitSignalPumps(ctx, ctrlSub, stateSub)
	defer stopPumps()

	timer := time.NewTimer(max(time.Duration(0), time.Until(deadline)))
	defer timer.Stop()
	poll := time.NewTicker(managedEventAwaitPollInterval)
	defer poll.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case subErr := <-errCh:
			return nil, controlError(subErr)
		case <-timer.C:
			return s.finishManagedAwaitOnTimeout(ctx, key, waitKey, eventIDs, completionMinSeq, timeoutSec, message)
		case <-wake:
		case <-poll.C:
		}
		receipt, ready, err := s.inspectManagedAwait(ctx, key, waitKey, eventIDs, completionMinSeq, message)
		if err != nil {
			return nil, err
		}
		if ready {
			return marshalEventAwaitReceipt(receipt)
		}
	}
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

func (s *Operator) finishManagedAwaitOnTimeout(
	ctx context.Context,
	key store.TurnKey,
	waitKey domain.EventWaitKey,
	eventIDs []string,
	completionMinSeq map[string]int64,
	timeoutSec int64,
	message string,
) ([]byte, error) {
	receipt, ready, err := s.inspectManagedAwait(ctx, key, waitKey, eventIDs, completionMinSeq, message)
	if err != nil {
		return nil, err
	}
	if ready {
		return marshalEventAwaitReceipt(receipt)
	}
	return marshalEventAwaitReceipt(managedEventAwaitReceipt{
		Status:         "timeout",
		Timestamp:      s.currentTime().UTC(),
		Events:         eventIDs,
		TimeoutSeconds: timeoutSec,
		Message:        strings.TrimSpace(message),
	})
}

func (s *Operator) inspectManagedAwait(
	ctx context.Context,
	key store.TurnKey,
	waitKey domain.EventWaitKey,
	eventIDs []string,
	completionMinSeq map[string]int64,
	message string,
) (managedEventAwaitReceipt, bool, error) {
	if len(eventIDs) > 0 && s.events != nil {
		res, err := s.events.InspectForTimeout(ctx, eventbus.InspectForTimeoutRequest{
			Wait:             waitKey,
			EventIDs:         eventIDs,
			CompletionMinSeq: completionMinSeq,
			RequireListeners: false,
		})
		if err != nil {
			return managedEventAwaitReceipt{}, false, err
		}
		if res.Occurred && res.Event != nil {
			return managedEventAwaitReceipt{
				Status:     "event",
				Timestamp:  s.currentTime().UTC(),
				Events:     eventIDs,
				EventID:    res.Event.EventID,
				OccurredAt: res.Event.OccurredAt,
				Payload:    res.Event.Payload,
				Message:    strings.TrimSpace(message),
			}, true, nil
		}
	}
	return s.checkManagedAwaitControls(ctx, key, eventIDs, message)
}

func (s *Operator) checkManagedAwaitControls(
	ctx context.Context,
	key store.TurnKey,
	eventIDs []string,
	message string,
) (managedEventAwaitReceipt, bool, error) {
	snap, err := s.turns.Inspect(ctx, key)
	if err != nil {
		return managedEventAwaitReceipt{}, false, controlError(err)
	}
	if snap.Cancel != nil {
		return managedEventAwaitReceipt{
			Status:    "cancelled",
			Timestamp: s.currentTime().UTC(),
			Events:    eventIDs,
			Message:   strings.TrimSpace(message),
		}, true, nil
	}
	if len(snap.Pending) > 0 {
		return managedEventAwaitReceipt{
			Status:       "steer",
			Timestamp:    s.currentTime().UTC(),
			Events:       eventIDs,
			PendingCount: len(snap.Pending),
			Message:      strings.TrimSpace(message),
		}, true, nil
	}
	return managedEventAwaitReceipt{}, false, nil
}

func (s *Operator) loadManagedCompletionMinSeq(
	ctx context.Context,
	tenantID uuid.UUID,
	events []eventbuspub.DynamicEventID,
) (map[string]int64, error) {
	minSeq := make(map[string]int64)
	var targets []eventbuspub.DynamicEventID
	for _, ev := range events {
		if ev.IsCompletion() {
			targets = append(targets, ev)
		}
	}
	if len(targets) == 0 || s.pool == nil || s.store == nil {
		return minSeq, nil
	}
	err := s.pool.WithinTenantRead(ctx, tenantID, func(rCtx context.Context, r db.Reader) error {
		for _, ev := range targets {
			sid, ok := ev.SessionID()
			if !ok {
				continue
			}
			baseline, readErr := s.store.GetSessionBaseline(rCtx, r, tenantID, sid)
			if readErr != nil {
				if errors.Is(readErr, store.ErrTurnConflict) {
					continue
				}
				return readErr
			}
			if baseline.Exists && baseline.CompletionSeq > 0 {
				minSeq[ev.String()] = baseline.CompletionSeq
			}
		}
		return nil
	})
	return minSeq, err
}

func (s *Operator) cleanupManagedAwaitListeners(ctx context.Context, waitKey domain.EventWaitKey, eventIDs []string) {
	if s.events == nil || len(eventIDs) == 0 {
		return
	}
	cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), managedEventCleanupTimeout)
	defer cancel()
	_, _ = s.events.DeleteWaitListeners(cleanCtx, waitKey, eventIDs)
}

func (s *Operator) currentTime() time.Time {
	if s != nil && s.now != nil {
		return s.now()
	}
	return time.Now()
}

func marshalEventAwaitReceipt(receipt managedEventAwaitReceipt) ([]byte, error) {
	return json.Marshal(receipt)
}
