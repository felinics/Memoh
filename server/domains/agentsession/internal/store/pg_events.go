package store

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	eventssqlc "github.com/felinics/memoh/v2/server/domains/agentsession/internal/store/sqlcgen/events"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

const (
	DefaultEventRetentionTTL                   = 24 * time.Hour
	DefaultEventRetentionGrace                 = time.Hour
	DefaultImmediateDeliveryMaxListeners int32 = 16

	CompletionApplyApplied        CompletionApplyStatus = "applied"
	CompletionApplyAlreadyApplied CompletionApplyStatus = "already_applied"
	CompletionApplyStale          CompletionApplyStatus = "stale"
)

var (
	ErrProjectionBehind            = errors.New("agentcore: completion event projection lags behind primary watermark")
	ErrCompletionSequenceGap       = errors.New("agentcore: completion lifecycle sequence gap")
	ErrCompletionSequenceConflict  = errors.New("agentcore: completion lifecycle sequence conflict")
	ErrCompletionProtocolViolation = errors.New("agentcore: completion lifecycle protocol violation")
	ErrWaitListenersMissing        = errors.New("agentcore: expected dynamic wait listeners are missing")
	ErrEventStillInUse             = errors.New("agentcore: expired event still has unsettled listeners")
)

type CompletionApplyStatus string

type EventWaitParams struct {
	Wait     domain.EventWaitKey
	EventIDs []string
	// CompletionMinSeq is the primary watermark that each completion event must have reached.
	CompletionMinSeq map[string]int64
	// CompletionAfterSeq excludes completions at or below a sequence. Only a later one satisfies the wait.
	CompletionAfterSeq  map[string]int64
	TimeoutAt           time.Time
	EventDeadline       time.Time
	RequireListeners    bool
	AllowPartial        bool
	DeferredCompletions map[string]bool
}

type OccurEventParams struct {
	TenantID                uuid.UUID
	EventID                 string
	Payload                 jsontext.Value
	Deadline                time.Time
	Retention               time.Duration
	Now                     time.Time
	ImmediateCandidateLimit int32
}

type OccurEventResult struct {
	Event           domain.DynamicEvent
	AlreadyOccurred bool
	// NotifiedCount counts bound listeners that require push notification.
	NotifiedCount       int64
	ImmediateCandidates []domain.EventListener
}

type ResetCompletionParams struct {
	TenantID  uuid.UUID
	SessionID public.SessionID
	Seq       int64
	Now       time.Time
}

type ResetCompletionResult struct {
	Status     CompletionApplyStatus
	AppliedSeq int64
}

type EventKey struct {
	TenantID uuid.UUID
	EventID  string
}

type ExpectedEventListenerKey struct {
	TenantID          uuid.UUID
	EventID           string
	ListenerSessionID public.SessionID
	InstanceID        string
}

type OccurCompletionParams struct {
	TenantID                uuid.UUID
	SessionID               public.SessionID
	Seq                     int64
	SourceEventID           string
	Payload                 jsontext.Value
	Deadline                time.Time
	Retention               time.Duration
	Now                     time.Time
	ImmediateCandidateLimit int32
}

type OccurCompletionResult struct {
	Status     CompletionApplyStatus
	AppliedSeq int64
	Event      *domain.DynamicEvent
	// NotifiedCount counts bound listeners that require push notification.
	NotifiedCount       int64
	ImmediateCandidates []domain.EventListener
}

type ResolveWaitEventParams struct {
	Wait               domain.EventWaitKey
	EventID            string
	CompletionSourceID string
}

// EventStore serializes every mutation on the event row. Lock the union of
// keys in byte order, then resolve waits in the caller's order.
type EventStore struct {
	q *eventssqlc.Queries
}

// The system reader can see this entire object. Keep sources and payloads
// exclusively in the tenant-only columns, never in a listener.
type listener struct {
	TimeoutAt     time.Time  `json:"timeout_at"`
	CreatedAt     time.Time  `json:"created_at"`
	OccurredAt    *time.Time `json:"occurred_at,omitzero"`
	CompletionSeq int64      `json:"completion_seq,omitzero"`
}

type listenerSet map[string]*listener

type frozenResult struct {
	SourceID string         `json:"source_id"`
	Payload  jsontext.Value `json:"payload"`
}

type lockedEvent struct {
	eventssqlc.PendingEvent
	listeners listenerSet
	frozen    map[int64]frozenResult
}

type listenerChange struct {
	EventID         string      `json:"event_id"`
	Listeners       listenerSet `json:"listeners"`
	PendingDeadline *time.Time  `json:"pending_deadline,omitzero"`
	DropSeq         string      `json:"drop_seq,omitzero"`
	placeholder     bool
}

func NewEventStore() *EventStore {
	return &EventStore{q: eventssqlc.New()}
}

func listenerKey(session public.SessionID, instance string) string {
	return session.UUID().String() + ":" + instance
}

func decodeListeners(data []byte) (listenerSet, error) {
	var ls listenerSet
	if err := json.Unmarshal(data, &ls, json.RejectUnknownMembers(true)); err != nil {
		return nil, wrapEventStoreErr(err, "invalid event listeners")
	}
	return ls, nil
}

func (l *listener) bind(now time.Time, seq *int64) {
	l.OccurredAt = &now
	if seq != nil {
		l.CompletionSeq = *seq
	}
}

func (l *listener) candidate(tenant uuid.UUID, id, key string) (domain.EventListener, error) {
	session, instance, _ := strings.Cut(key, ":")
	sid, err := uuid.Parse(session)
	if err != nil {
		return domain.EventListener{}, wrapEventStoreErr(err, "invalid listener session")
	}
	return domain.EventListener{
		TenantID: tenant, EventID: id, ListenerSessionID: public.SessionIDFromUUID(sid), InstanceID: instance,
		TimeoutAt: l.TimeoutAt.UTC(), OccurredAt: l.OccurredAt, Completion: l.CompletionSeq > 0,
	}, nil
}

func decodeEvent(row eventssqlc.PendingEvent) (*lockedEvent, error) {
	ls, err := decodeListeners(row.Listeners)
	if err != nil {
		return nil, err
	}
	return &lockedEvent{PendingEvent: row, listeners: ls}, nil
}

// Session addresses are reserved. Only completion uses the sequenced protocol;
// the internal relay publishes each canonical turn stop as a one-shot event.
func validateSessionEvent(id string, allowCompletion bool) error {
	if !strings.HasPrefix(id, "session:") {
		return nil
	}
	ev, err := eventbuspub.ParseDynamicEventID(id)
	if err != nil || (ev.Kind() != eventbuspub.KindTurnStopped && !ev.IsCompletion()) {
		return apperr.Wrap(ErrCompletionProtocolViolation, apperr.KindPrecondition, public.CodeInvalidInput, "malformed session:* event_id")
	}
	if ev.IsCompletion() && !allowCompletion {
		return apperr.Wrap(ErrCompletionProtocolViolation, apperr.KindPrecondition, public.CodeInvalidInput, "session completion requires OccurCompletion")
	}
	return nil
}

func prepareWaitBatch(waits []EventWaitParams, register bool) (eventssqlc.EnsurePendingEventsParams, error) {
	var args eventssqlc.EnsurePendingEventsParams
	keys := make(map[domain.EventWaitKey]bool, len(waits))
	ids := make(map[string]struct{})
	for i := range waits {
		w := &waits[i]
		key, err := normalizeStoreWaitKey(w.Wait)
		if err != nil {
			return args, err
		}
		if keys[key] || (i > 0 && key.TenantID != args.TenantID) {
			return args, invalidField("wait", apperr.ViolationInvalidFormat, "waits must be distinct and belong to one tenant")
		}
		keys[key], w.Wait, args.TenantID = true, key, key.TenantID
		w.EventIDs, err = normalizeStoreEventIDs(w.EventIDs)
		if err != nil {
			return args, err
		}
		if register && len(w.EventIDs) != 0 {
			if w.TimeoutAt.IsZero() {
				return args, invalidField("timeout_at", apperr.ViolationRequired, "dynamic waits require timeout_at")
			}
			w.TimeoutAt = w.TimeoutAt.UTC().Truncate(time.Microsecond)
			w.EventDeadline = resolvePendingRegisterDeadline(w.EventDeadline, w.TimeoutAt).Truncate(time.Microsecond)
			// Only unresolved waits may extend a new event's deadline.
			if args.Deadline == nil || w.EventDeadline.Before(*args.Deadline) {
				args.Deadline = &w.EventDeadline
			}
		}
		for _, id := range w.EventIDs {
			if err = validateSessionEvent(id, true); err != nil {
				return args, err
			}
			ids[id] = struct{}{}
		}
	}
	args.EventIds = slices.Collect(maps.Keys(ids))
	return args, nil
}

// ResolveWaitBatch evaluates every wait against one locked snapshot before
// registering any listener. Time is sampled after the final lock.
func (s *EventStore) ResolveWaitBatch(ctx context.Context, tx db.Tx, requests []EventWaitParams, register bool, explicitNow time.Time) ([]domain.EventResolution, error) {
	waits := slices.Clone(requests)
	args, err := prepareWaitBatch(waits, register)
	if err != nil {
		return nil, err
	}
	results := make([]domain.EventResolution, len(waits))
	if len(args.EventIds) == 0 {
		return results, nil
	}
	conn := raw.UnwrapTx(tx)
	args.Now = clockOverride(explicitNow)
	events, created, err := s.lockEvents(ctx, conn, args, register)
	if err != nil {
		return nil, err
	}
	now, err := s.eventTime(ctx, conn, explicitNow)
	if err != nil {
		return nil, err
	}
	for i, wait := range waits {
		results[i], err = resolveWait(wait, events, now)
		if err != nil {
			return nil, err
		}
	}
	if !register {
		return results, nil
	}
	if err = s.registerWaits(ctx, conn, waits, results, events, now); err != nil {
		return nil, err
	}
	if len(created) != 0 {
		err = s.q.DeleteEmptyEventPlaceholders(ctx, conn, eventssqlc.DeleteEmptyEventPlaceholdersParams{TenantID: args.TenantID, EventIds: created})
		if err != nil {
			return nil, wrapEventStoreErr(err, "failed to remove unused events")
		}
	}
	return results, nil
}

func checkWatermarks(events map[string]*lockedEvent, minSeqs map[string]int64) error {
	for id, minSeq := range minSeqs {
		e := events[id]
		if minSeq > 0 && (e == nil || e.CompletionSeq == nil || *e.CompletionSeq < minSeq) {
			return apperr.Wrap(ErrProjectionBehind, apperr.KindDependency, public.CodeStoreFailed, "completion event projection lags behind primary watermark")
		}
	}
	return nil
}

func resolveWait(wait EventWaitParams, events map[string]*lockedEvent, now time.Time) (domain.EventResolution, error) {
	key := listenerKey(wait.Wait.SessionID, wait.Wait.InstanceID)
	if wait.AllowPartial {
		return resolvePartialWait(wait, events, key, now)
	}
	if err := checkWatermarks(events, wait.CompletionMinSeq); err != nil {
		return domain.EventResolution{}, err
	}
	bound, err := findBoundWaitEvent(wait, events, key)
	if err != nil {
		return domain.EventResolution{}, err
	}
	if bound == nil {
		bound = firstVisibleEvent(wait.EventIDs, events, now, key, wait.CompletionAfterSeq)
	}
	return domain.EventResolution{Occurred: bound != nil, Event: bound}, nil
}

func resolvePartialWait(wait EventWaitParams, events map[string]*lockedEvent, key string, now time.Time) (domain.EventResolution, error) {
	bound, err := findBoundWaitEvent(wait, events, key)
	if err != nil || bound != nil {
		return domain.EventResolution{Occurred: bound != nil, Event: bound}, err
	}
	unconfirmed := false
	for _, id := range wait.EventIDs {
		e := events[id]
		if wait.DeferredCompletions[id] || eventBehindMinSeq(e, wait.CompletionMinSeq[id]) {
			unconfirmed = true
			continue
		}
		if isVisibleEvent(e, now, key, wait.CompletionAfterSeq[id]) {
			return domain.EventResolution{Occurred: true, Event: new(dynamicEventFromModel(e.PendingEvent))}, nil
		}
	}
	return domain.EventResolution{Unconfirmed: unconfirmed}, nil
}

func findBoundWaitEvent(wait EventWaitParams, events map[string]*lockedEvent, key string) (*domain.DynamicEvent, error) {
	registered := 0
	var bound *domain.DynamicEvent
	for _, id := range wait.EventIDs {
		e := events[id]
		if e == nil || e.listeners[key] == nil {
			continue
		}
		registered++
		if bound == nil && e.listeners[key].OccurredAt != nil {
			var err error
			bound, err = e.boundEvent(e.listeners[key])
			if err != nil {
				return nil, err
			}
		}
	}
	// An immediate hit pins only its winner. A visible event alone is not
	// evidence that this particular wait ever registered.
	if wait.RequireListeners && registered != len(wait.EventIDs) && (registered != 1 || bound == nil) {
		return nil, apperr.Wrap(ErrWaitListenersMissing, apperr.KindDependency, public.CodeStoreFailed, "missing registered event listener")
	}
	return bound, nil
}

func eventBehindMinSeq(e *lockedEvent, minSeq int64) bool {
	return minSeq > 0 && (e == nil || e.CompletionSeq == nil || *e.CompletionSeq < minSeq)
}

// Publishing a completion binds every registered listener. A listener that is still unbound next to a
// visible completion was registered to wait for a later one, so later reads must skip it too.
func firstVisibleEvent(ids []string, events map[string]*lockedEvent, now time.Time, key string, after map[string]int64) *domain.DynamicEvent {
	for _, id := range ids {
		e := events[id]
		if isVisibleEvent(e, now, key, after[id]) {
			return new(dynamicEventFromModel(e.PendingEvent))
		}
	}
	return nil
}

func isVisibleEvent(e *lockedEvent, now time.Time, key string, after int64) bool {
	if e == nil || e.OccurredAt == nil || !e.Deadline.After(now) {
		return false
	}
	if e.CompletionSeq != nil {
		l := e.listeners[key]
		if l != nil && l.OccurredAt == nil || *e.CompletionSeq <= after {
			return false
		}
	}
	return true
}

func (e *lockedEvent) boundEvent(l *listener) (*domain.DynamicEvent, error) {
	if l.CompletionSeq == 0 || (e.OccurredAt != nil && e.CompletionSeq != nil && l.CompletionSeq == *e.CompletionSeq) {
		return new(dynamicEventFromModel(e.PendingEvent)), nil
	}
	// Publication and resolution of the current result never decode history.
	if e.frozen == nil {
		if err := json.Unmarshal(e.FrozenPayloads, &e.frozen); err != nil {
			return nil, wrapEventStoreErr(err, "invalid frozen completion")
		}
	}
	result, ok := e.frozen[l.CompletionSeq]
	if !ok {
		return nil, apperr.Wrap(ErrWaitListenersMissing, apperr.KindDependency, public.CodeStoreFailed, "missing bound completion")
	}
	return &domain.DynamicEvent{
		TenantID: e.TenantID, EventID: e.EventID, OccurredAt: new(l.OccurredAt.UTC()),
		CompletionSeq: new(l.CompletionSeq), CompletionSourceID: result.SourceID, Payload: result.Payload.Clone(),
		CreatedAt: l.CreatedAt, UpdatedAt: l.CreatedAt,
	}, nil
}

func (e *lockedEvent) register(wait EventWaitParams, hit bool, now time.Time) (bool, error) {
	key := listenerKey(wait.Wait.SessionID, wait.Wait.InstanceID)
	l := e.listeners[key]
	if l != nil && l.OccurredAt != nil {
		return false, nil
	}
	changed := false
	if !hit && e.CompletionSeq == nil && (e.OccurredAt != nil || e.Deadline.Before(wait.EventDeadline)) {
		if e.OccurredAt != nil && len(e.listeners) != 0 {
			return false, eventStillInUse()
		}
		e.OccurredAt, e.Deadline = nil, &wait.EventDeadline
		changed = true
	}
	if l == nil {
		l = &listener{CreatedAt: now}
		e.listeners[key] = l
	}
	if hit {
		l.bind(e.OccurredAt.UTC(), e.CompletionSeq)
		changed = true
	}
	if !l.TimeoutAt.Equal(wait.TimeoutAt) {
		l.TimeoutAt = wait.TimeoutAt
		changed = true
	}
	return changed, nil
}

func eventStillInUse() error {
	return apperr.Wrap(ErrEventStillInUse, apperr.KindConflict, public.CodeClockConflict, "retry after the previous event settles")
}

func (s *EventStore) Occur(ctx context.Context, tx db.Tx, params OccurEventParams) (OccurEventResult, error) {
	if params.TenantID == uuid.Nil() {
		return OccurEventResult{}, invalidField("tenant_id", apperr.ViolationRequired, "tenant_id must not be nil")
	}
	id, err := normalizeStoreEventID(params.EventID)
	if err != nil {
		return OccurEventResult{}, err
	}
	if err = validateSessionEvent(id, false); err != nil {
		return OccurEventResult{}, err
	}
	payload, err := normalizePayload(params.Payload)
	if err != nil {
		return OccurEventResult{}, err
	}
	params.EventID, params.Payload = id, payload
	conn := raw.UnwrapTx(tx)
	e, created, err := s.lockPublication(ctx, conn, params)
	if err != nil {
		return OccurEventResult{}, err
	}
	if created {
		return OccurEventResult{Event: dynamicEventFromModel(e.PendingEvent)}, nil
	}
	if e.CompletionSeq != nil {
		return OccurEventResult{}, apperr.Wrap(ErrCompletionProtocolViolation, apperr.KindPrecondition, public.CodeInvalidInput, "ordinary occurrence cannot replace a completion")
	}
	now, err := s.eventTime(ctx, conn, params.Now)
	if err != nil {
		return OccurEventResult{}, err
	}
	if e.OccurredAt != nil {
		if e.Deadline.After(now) {
			return OccurEventResult{AlreadyOccurred: true, Event: dynamicEventFromModel(e.PendingEvent)}, nil
		}
		if len(e.listeners) != 0 {
			return OccurEventResult{}, eventStillInUse()
		}
	}
	return s.publish(ctx, conn, e, eventssqlc.MarkEventOccurredParams{
		TenantID: params.TenantID, EventID: id, Now: now, Payload: payload,
		Deadline: resolveOccurredDeadline(params.Deadline, now, params.Retention),
	}, params.ImmediateCandidateLimit)
}

// Validate the entire request before taking any locks. Only a reset may
// reach the sequence check without a source.
func (p *OccurCompletionParams) prepare(op domain.CompletionOperation) (string, error) {
	if p.TenantID == uuid.Nil() {
		return "", invalidField("tenant_id", apperr.ViolationRequired, "tenant_id must not be nil")
	}
	if p.Seq <= 0 {
		return "", invalidField("seq", apperr.ViolationMinValue, "completion seq must be positive")
	}
	id, err := eventbuspub.SessionCompleted(p.SessionID)
	if err != nil {
		return "", invalidField("session_id", apperr.ViolationInvalidFormat, err.Error())
	}
	if op == domain.CompletionOpReset {
		return id.String(), nil
	}
	p.SourceEventID, err = normalizeStoreEventID(p.SourceEventID)
	if err != nil {
		return "", invalidField("source_event_id", apperr.ViolationInvalidFormat, "invalid completion source")
	}
	p.Payload, err = normalizePayload(p.Payload)
	return id.String(), err
}

func (e *lockedEvent) checkSequence(seq int64, source string) (CompletionApplyStatus, error) {
	if e.CompletionSeq == nil {
		return "", apperr.Wrap(ErrCompletionProtocolViolation, apperr.KindInternal, public.CodeStoreFailed, "completion address missing watermark")
	}
	applied := *e.CompletionSeq
	switch {
	case seq < applied:
		return CompletionApplyStale, nil
	case seq == applied:
		if e.CompletionSourceID == nil && source != "" {
			// GC must never allow a replay to resurrect expired payloads.
			return CompletionApplyStale, nil
		}
		if e.CompletionSourceID != nil && *e.CompletionSourceID != source {
			return "", apperr.Wrap(ErrCompletionSequenceConflict, apperr.KindConflict, public.CodeClockConflict, "sequence already applied with a different source")
		}
		return CompletionApplyAlreadyApplied, nil
	case seq > applied+1:
		return "", apperr.Wrap(ErrCompletionSequenceGap, apperr.KindConflict, public.CodeClockConflict, "preceding completion intent has not been applied yet")
	case source != "" && e.OccurredAt != nil:
		return "", apperr.Wrap(ErrCompletionProtocolViolation, apperr.KindConflict, public.CodeClockConflict, "consecutive completions require an intervening reset")
	default:
		return CompletionApplyApplied, nil
	}
}

func (s *EventStore) ResetCompletion(ctx context.Context, tx db.Tx, params ResetCompletionParams) (ResetCompletionResult, error) {
	res, err := s.applyCompletion(ctx, tx, domain.CompletionOpReset, OccurCompletionParams{
		TenantID:  params.TenantID,
		SessionID: params.SessionID,
		Seq:       params.Seq,
		Now:       params.Now,
	})
	return ResetCompletionResult{Status: res.Status, AppliedSeq: res.AppliedSeq}, err
}

func (s *EventStore) OccurCompletion(ctx context.Context, tx db.Tx, params OccurCompletionParams) (OccurCompletionResult, error) {
	return s.applyCompletion(ctx, tx, domain.CompletionOpComplete, params)
}

func (s *EventStore) GetEvent(ctx context.Context, r db.Reader, tenantID uuid.UUID, eventID string) (domain.DynamicEvent, bool, error) {
	row, ok, err := s.readEvent(ctx, r, tenantID, eventID)
	return dynamicEventFromModel(row), ok, err
}

func (s *EventStore) ResolveWaitEvent(ctx context.Context, r db.Reader, params ResolveWaitEventParams) (domain.DynamicEvent, bool, error) {
	wait, err := normalizeStoreWaitKey(params.Wait)
	if err != nil {
		return domain.DynamicEvent{}, false, err
	}
	row, ok, err := s.readEvent(ctx, r, wait.TenantID, params.EventID)
	if err != nil || !ok {
		return domain.DynamicEvent{}, false, err
	}
	e, err := decodeEvent(row)
	if err != nil {
		return domain.DynamicEvent{}, false, err
	}
	l := e.listeners[listenerKey(wait.SessionID, wait.InstanceID)]
	if l == nil || l.OccurredAt == nil {
		return domain.DynamicEvent{}, false, nil
	}
	ev, err := e.boundEvent(l)
	if err != nil {
		return domain.DynamicEvent{}, false, err
	}
	if src := strings.TrimSpace(params.CompletionSourceID); src != "" && src != ev.CompletionSourceID {
		return domain.DynamicEvent{}, false, nil
	}
	return *ev, true, nil
}

func (s *EventStore) DeleteWaitListeners(ctx context.Context, tx db.Tx, wait domain.EventWaitKey, eventIDs []string) (int64, error) {
	wait, err := normalizeStoreWaitKey(wait)
	if err != nil {
		return 0, err
	}
	ids, err := normalizeStoreEventIDs(eventIDs)
	if err != nil || len(ids) == 0 {
		return 0, err
	}
	conn := raw.UnwrapTx(tx)
	rows, err := s.lockListeners(ctx, conn, wait.TenantID, ids)
	if err != nil {
		return 0, err
	}
	key := listenerKey(wait.SessionID, wait.InstanceID)
	changes := rows[:0]
	var empty []string
	for _, row := range rows {
		ls := row.Listeners
		if l := ls[key]; l != nil {
			delete(ls, key)
			row.DropSeq = ls.unreferenced(l.CompletionSeq)
			changes = append(changes, row)
			if len(ls) == 0 && row.placeholder {
				empty = append(empty, row.EventID)
			}
		}
	}
	if err = s.saveListeners(ctx, conn, wait.TenantID, changes, time.Time{}); err != nil {
		return 0, err
	}
	if len(empty) > 0 {
		err = s.q.DeleteEmptyEventPlaceholders(ctx, conn, eventssqlc.DeleteEmptyEventPlaceholdersParams{TenantID: wait.TenantID, EventIds: empty})
		if err != nil {
			return 0, wrapEventStoreErr(err, "failed to delete empty event placeholders")
		}
	}
	return int64(len(changes)), nil
}

func (ls listenerSet) unreferenced(seq int64) string {
	if seq == 0 {
		return ""
	}
	for _, other := range ls {
		if other.CompletionSeq == seq {
			return ""
		}
	}
	return strconv.FormatInt(seq, 10)
}

func (s *EventStore) CountPendingEventListeners(ctx context.Context, r db.GlobalReader) (int64, error) {
	count, err := s.q.CountPendingEventListeners(ctx, raw.UnwrapActiveGlobalTx(r))
	if err != nil {
		return 0, wrapEventStoreErr(err, "failed to count pending event listeners")
	}
	return count, nil
}

func (s *EventStore) ListExistingEventListenersByTargets(ctx context.Context, r db.GlobalReader, targets []ExpectedEventListenerKey) (map[ExpectedEventListenerKey]struct{}, error) {
	out := make(map[ExpectedEventListenerKey]struct{}, len(targets))
	if len(targets) == 0 {
		return out, nil
	}
	args := eventssqlc.ListExistingEventListenersByTargetsParams{}
	for _, t := range targets {
		args.TenantIds = append(args.TenantIds, t.TenantID)
		args.EventIds = append(args.EventIds, t.EventID)
		args.ListenerKeys = append(args.ListenerKeys, listenerKey(t.ListenerSessionID, t.InstanceID))
	}
	ordinals, err := s.q.ListExistingEventListenersByTargets(ctx, raw.UnwrapActiveGlobalTx(r), args)
	if err != nil {
		return nil, wrapEventStoreErr(err, "failed to list existing event listeners by targets")
	}
	for _, ord := range ordinals {
		out[targets[ord-1]] = struct{}{}
	}
	return out, nil
}

func (s *EventStore) ScanAppliedCompletionWatermarks(
	ctx context.Context, r db.GlobalReader, after *EventKey, limit int32,
) ([]AppliedCompletionWatermark, *EventKey, error) {
	lim, err := normalizeAwaitScanLimit(limit)
	if err != nil {
		return nil, nil, err
	}
	conn := raw.UnwrapActiveGlobalTx(r)
	if after == nil {
		rows, queryErr := s.q.ListAppliedCompletionWatermarksFirst(ctx, conn, lim+1)
		return appliedWatermarkPage(rows, lim, queryErr)
	}
	rows, err := s.q.ListAppliedCompletionWatermarksAfter(ctx, conn, eventssqlc.ListAppliedCompletionWatermarksAfterParams{
		AfterTenantID: after.TenantID, AfterEventID: after.EventID, PageLimit: lim + 1,
	})
	return appliedWatermarkPage(rows, lim, err)
}

func appliedWatermarkPage[R eventssqlc.ListAppliedCompletionWatermarksFirstRow | eventssqlc.ListAppliedCompletionWatermarksAfterRow](
	rows []R, lim int32, err error,
) ([]AppliedCompletionWatermark, *EventKey, error) {
	if err != nil {
		return nil, nil, wrapEventStoreErr(err, "failed to scan applied completion watermarks")
	}
	var next *EventKey
	if len(rows) > int(lim) {
		rows = rows[:lim]
		last := eventssqlc.ListAppliedCompletionWatermarksFirstRow(rows[lim-1])
		next = &EventKey{TenantID: last.TenantID, EventID: last.EventID}
	}
	page := make([]AppliedCompletionWatermark, len(rows))
	for i, item := range rows {
		row := eventssqlc.ListAppliedCompletionWatermarksFirstRow(item)
		id, parseErr := eventbuspub.ParseDynamicEventID(row.EventID)
		if parseErr != nil || !id.IsCompletion() {
			return nil, nil, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "positive watermark has an invalid completion event ID")
		}
		sessionID, _ := id.SessionID()
		page[i] = AppliedCompletionWatermark{TenantID: row.TenantID, SessionID: sessionID, AppliedSeq: row.AppliedSeq}
	}
	return page, next, nil
}

func (s *EventStore) ListCompletionWatermarksByTargets(ctx context.Context, r db.GlobalReader, tenantIDs []uuid.UUID, eventIDs []string) (map[EventKey]int64, error) {
	if len(tenantIDs) != len(eventIDs) {
		return nil, invalidField("event_ids", apperr.ViolationInvalidFormat, "tenant_ids and event_ids must have identical length")
	}
	if len(tenantIDs) == 0 {
		return map[EventKey]int64{}, nil
	}
	rows, err := s.q.ListCompletionWatermarksByTargets(ctx, raw.UnwrapActiveGlobalTx(r), eventssqlc.ListCompletionWatermarksByTargetsParams{
		TenantIds: tenantIDs, EventIds: eventIDs,
	})
	if err != nil {
		return nil, wrapEventStoreErr(err, "failed to list completion watermarks by target")
	}
	out := make(map[EventKey]int64, len(rows))
	for _, row := range rows {
		out[EventKey{TenantID: row.TenantID, EventID: row.EventID}] = *row.CompletionSeq
	}
	return out, nil
}

// Both operations advance the same watermark under the event row lock.
func (s *EventStore) applyCompletion(ctx context.Context, tx db.Tx, op domain.CompletionOperation, params OccurCompletionParams) (OccurCompletionResult, error) {
	id, err := params.prepare(op)
	if err != nil {
		return OccurCompletionResult{}, err
	}
	conn := raw.UnwrapTx(tx)
	e, now, err := s.lockCompletion(ctx, conn, params.TenantID, id, params.Now)
	if err != nil {
		return OccurCompletionResult{}, err
	}
	status, err := e.checkSequence(params.Seq, params.SourceEventID)
	if err != nil {
		return OccurCompletionResult{}, err
	}
	result := OccurCompletionResult{Status: status, AppliedSeq: params.Seq}
	if status != CompletionApplyApplied {
		result.AppliedSeq = *e.CompletionSeq
		if op == domain.CompletionOpComplete && status == CompletionApplyAlreadyApplied {
			result.Event = new(dynamicEventFromModel(e.PendingEvent))
		}
		return result, nil
	}
	if op == domain.CompletionOpReset {
		n, resetErr := s.q.RetireCompletions(ctx, conn, eventssqlc.RetireCompletionsParams{
			TenantID: params.TenantID, EventIds: []string{id}, Now: now, ResetSeq: &params.Seq,
		})
		if resetErr != nil {
			return OccurCompletionResult{}, wrapEventStoreErr(resetErr, "failed to reset completion")
		}
		if n != 1 {
			return OccurCompletionResult{}, apperr.Wrap(ErrCompletionSequenceConflict, apperr.KindConflict, public.CodeClockConflict, "missing locked completion")
		}
		return result, nil
	}
	res, err := s.publish(ctx, conn, e, eventssqlc.MarkEventOccurredParams{
		TenantID: params.TenantID, EventID: id, Now: now, Payload: params.Payload,
		CompletionSeq: &params.Seq, CompletionSourceID: &params.SourceEventID,
		Deadline: resolveOccurredDeadline(params.Deadline, now, params.Retention),
	}, params.ImmediateCandidateLimit)
	if err != nil {
		return OccurCompletionResult{}, err
	}
	return OccurCompletionResult{
		Status:              status,
		AppliedSeq:          params.Seq,
		Event:               &res.Event,
		NotifiedCount:       res.NotifiedCount,
		ImmediateCandidates: res.ImmediateCandidates,
	}, nil
}

func (s *EventStore) readEvent(ctx context.Context, r db.Reader, tenantID uuid.UUID, eventID string) (eventssqlc.PendingEvent, bool, error) {
	if tenantID == uuid.Nil() {
		return eventssqlc.PendingEvent{}, false, invalidField("tenant_id", apperr.ViolationRequired, "tenant_id must not be nil")
	}
	id, err := normalizeStoreEventID(eventID)
	if err != nil {
		return eventssqlc.PendingEvent{}, false, err
	}
	row, err := s.q.GetPendingEvent(ctx, raw.UnwrapReader(r), eventssqlc.GetPendingEventParams{TenantID: tenantID, EventID: id})
	if errors.Is(err, pgx.ErrNoRows) {
		return row, false, nil
	}
	if err != nil {
		return row, false, wrapEventStoreErr(err, "failed to load pending event")
	}
	return row, true, nil
}

func (s *EventStore) lockEvents(ctx context.Context, conn raw.DBTX, args eventssqlc.EnsurePendingEventsParams, create bool) (map[string]*lockedEvent, []string, error) {
	var created []string
	if create {
		var err error
		created, err = s.q.EnsurePendingEvents(ctx, conn, args)
		if err != nil {
			return nil, nil, wrapEventStoreErr(err, "failed to create or lock events")
		}
	}
	rows, err := s.q.LockPendingEventsByIDs(ctx, conn, eventssqlc.LockPendingEventsByIDsParams{TenantID: args.TenantID, EventIds: args.EventIds})
	if err != nil {
		return nil, nil, wrapEventStoreErr(err, "failed to lock events")
	}
	if create && len(rows) != len(args.EventIds) {
		return nil, nil, apperr.New(apperr.KindDependency, public.CodeStoreFailed, "missing locked event")
	}
	events := make(map[string]*lockedEvent, len(rows))
	for _, row := range rows {
		event, decodeErr := decodeEvent(row)
		if decodeErr != nil {
			return nil, nil, decodeErr
		}
		events[row.EventID] = event
	}
	return events, created, nil
}

func (s *EventStore) eventTime(ctx context.Context, conn raw.DBTX, explicit time.Time) (time.Time, error) {
	if !explicit.IsZero() {
		return explicit.UTC().Truncate(time.Microsecond), nil
	}
	ts, err := s.q.GetStatementTimestamp(ctx, conn)
	if err != nil {
		return time.Time{}, wrapEventStoreErr(err, "failed to read event database time")
	}
	return ts.UTC(), nil
}

func (s *EventStore) registerWaits(ctx context.Context, conn raw.DBTX, waits []EventWaitParams, results []domain.EventResolution, events map[string]*lockedEvent, now time.Time) error {
	anyHit := slices.ContainsFunc(results, func(r domain.EventResolution) bool { return r.Occurred })
	anyUnconfirmed := slices.ContainsFunc(results, func(r domain.EventResolution) bool { return r.Unconfirmed })
	if !anyHit && anyUnconfirmed {
		return nil
	}
	changes := make(map[string]listenerChange)
	for i, wait := range waits {
		ids := wait.EventIDs
		if results[i].Occurred {
			ids = []string{results[i].Event.EventID}
		} else if wait.AllowPartial && (anyHit || results[i].Unconfirmed) {
			continue
		}
		for _, id := range ids {
			e := events[id]
			changed, err := e.register(wait, results[i].Occurred, now)
			if err != nil {
				return err
			}
			if changed {
				change := listenerChange{EventID: id, Listeners: e.listeners}
				if e.CompletionSeq == nil && e.OccurredAt == nil {
					change.PendingDeadline = e.Deadline
				}
				changes[id] = change
			}
		}
	}
	return s.saveListeners(ctx, conn, waits[0].Wait.TenantID, slices.Collect(maps.Values(changes)), now)
}

// Cleanup needs neither the current payload nor frozen results.
func (s *EventStore) lockListeners(ctx context.Context, conn raw.DBTX, tenant uuid.UUID, ids []string) ([]listenerChange, error) {
	rows, err := s.q.LockEventListeners(ctx, conn, eventssqlc.LockEventListenersParams{TenantID: tenant, EventIds: ids})
	if err != nil {
		return nil, wrapEventStoreErr(err, "failed to lock listeners")
	}
	changes := make([]listenerChange, len(rows))
	for i, row := range rows {
		ls, decodeErr := decodeListeners(row.Listeners)
		if decodeErr != nil {
			return nil, decodeErr
		}
		changes[i] = listenerChange{
			EventID: row.EventID, Listeners: ls,
			placeholder: row.OccurredAt == nil && (row.CompletionSeq == nil || *row.CompletionSeq == 0),
		}
	}
	return changes, nil
}

func (s *EventStore) saveListeners(ctx context.Context, conn raw.DBTX, tenant uuid.UUID, changes []listenerChange, now time.Time) error {
	if len(changes) == 0 {
		return nil
	}
	data, err := json.Marshal(changes)
	if err != nil {
		return wrapEventStoreErr(err, "failed to encode event listeners")
	}
	n, err := s.q.SaveEventListeners(ctx, conn, eventssqlc.SaveEventListenersParams{TenantID: tenant, Changes: data, Now: clockOverride(now)})
	if err != nil {
		return wrapEventStoreErr(err, "failed to update event listeners")
	}
	if n != int64(len(changes)) {
		return apperr.New(apperr.KindDependency, public.CodeStoreFailed, "missing locked event")
	}
	return nil
}

func (s *EventStore) lockPublication(ctx context.Context, conn raw.DBTX, params OccurEventParams) (*lockedEvent, bool, error) {
	now, err := s.eventTime(ctx, conn, params.Now)
	if err != nil {
		return nil, false, err
	}
	events, created, err := s.lockEvents(ctx, conn, eventssqlc.EnsurePendingEventsParams{
		TenantID: params.TenantID, EventIds: []string{params.EventID}, Now: &now, Payload: params.Payload,
		Deadline: new(resolveOccurredDeadline(params.Deadline, now, params.Retention)),
	}, true)
	return events[params.EventID], len(created) != 0, err
}

func (s *EventStore) lockCompletion(ctx context.Context, conn raw.DBTX, tenantID uuid.UUID, eventID string, explicitNow time.Time) (*lockedEvent, time.Time, error) {
	events, _, err := s.lockEvents(ctx, conn, eventssqlc.EnsurePendingEventsParams{
		TenantID: tenantID, EventIds: []string{eventID}, Now: clockOverride(explicitNow),
	}, true)
	if err != nil {
		return nil, time.Time{}, err
	}
	now, err := s.eventTime(ctx, conn, explicitNow)
	return events[eventID], now, err
}

func (s *EventStore) publish(ctx context.Context, conn raw.DBTX, e *lockedEvent, args eventssqlc.MarkEventOccurredParams, limit int32) (OccurEventResult, error) {
	var result OccurEventResult
	limit = resolveImmediateCandidateLimit(limit)
	for _, key := range slices.Sorted(maps.Keys(e.listeners)) {
		l := e.listeners[key]
		if l.OccurredAt != nil {
			continue
		}
		l.bind(args.Now, args.CompletionSeq)
		_, instanceID, _ := strings.Cut(key, ":")
		if domain.IsManagedAwaitInstanceID(instanceID) {
			continue
		}
		result.NotifiedCount++
		if len(result.ImmediateCandidates) < int(limit) {
			candidate, err := l.candidate(e.TenantID, e.EventID, key)
			if err != nil {
				return OccurEventResult{}, err
			}
			if args.CompletionSourceID != nil {
				candidate.CompletionSourceID = *args.CompletionSourceID
			}
			result.ImmediateCandidates = append(result.ImmediateCandidates, candidate)
		}
	}
	data, err := json.Marshal(e.listeners)
	if err != nil {
		return OccurEventResult{}, wrapEventStoreErr(err, "failed to encode event listeners")
	}
	args.Listeners = data
	row, err := s.q.MarkEventOccurred(ctx, conn, args)
	if err != nil {
		return OccurEventResult{}, wrapEventStoreErr(err, "failed to publish event")
	}
	result.Event = dynamicEventFromModel(row)
	return result, nil
}

func normalizePayload(rawPayload jsontext.Value) (jsontext.Value, error) {
	payload, err := domain.NormalizeEventPayload(rawPayload)
	if err != nil {
		return nil, apperr.WrapFieldError(err, public.CodeInvalidPayload, "invalid dynamic event payload", "payload", apperr.ViolationInvalidFormat, "event payload must be a single valid non-null JSON value")
	}
	return payload, nil
}

func normalizeStoreWaitKey(wait domain.EventWaitKey) (domain.EventWaitKey, error) {
	norm, err := wait.Normalized()
	if err != nil {
		return domain.EventWaitKey{}, apperr.WrapFieldError(err, public.CodeInvalidInput, "invalid event wait target",
			"wait", apperr.ViolationInvalidFormat, "wait target must specify nonzero tenant_id, session_id, and valid instance_id")
	}
	return norm, nil
}

func normalizeStoreEventID(rawID string) (string, error) {
	norm, err := domain.NormalizeEventID(rawID)
	if err != nil {
		return "", apperr.WrapFieldError(err, public.CodeInvalidInput, "invalid event identifier",
			"event_id", apperr.ViolationInvalidFormat, "event_id must be nonblank, bounded in length, and contain no control characters")
	}
	return norm, nil
}

func normalizeStoreEventIDs(rawIDs []string) ([]string, error) {
	norm, err := domain.NormalizeEventIDs(rawIDs)
	if err != nil {
		return nil, apperr.WrapFieldError(err, public.CodeInvalidInput, "invalid event identifiers",
			"event_ids", apperr.ViolationInvalidFormat, "event_ids must contain nonblank identifiers without control characters")
	}
	return norm, nil
}

func resolvePendingRegisterDeadline(explicit, timeoutAt time.Time) time.Time {
	if !explicit.IsZero() {
		return explicit.UTC()
	}
	return timeoutAt.UTC().Add(DefaultEventRetentionGrace)
}

func resolveOccurredDeadline(explicit, now time.Time, retention time.Duration) time.Time {
	if !explicit.IsZero() {
		return explicit.UTC()
	}
	if retention <= 0 {
		retention = DefaultEventRetentionTTL
	}
	return now.UTC().Add(retention)
}

func resolveImmediateCandidateLimit(limit int32) int32 {
	if limit < 0 {
		return 0
	}
	if limit == 0 {
		return DefaultImmediateDeliveryMaxListeners
	}
	return limit
}

func dynamicEventFromModel(row eventssqlc.PendingEvent) domain.DynamicEvent {
	ev := domain.DynamicEvent{
		TenantID: row.TenantID, EventID: row.EventID, Payload: slices.Clone(row.Payload),
		CompletionSeq: cloneInt64Ptr(row.CompletionSeq), CreatedAt: row.CreatedAt.UTC(), UpdatedAt: row.UpdatedAt.UTC(),
	}
	if row.OccurredAt != nil {
		ev.OccurredAt = new(row.OccurredAt.UTC())
	}
	if row.Deadline != nil {
		ev.Deadline = new(row.Deadline.UTC())
	}
	if row.CompletionSourceID != nil {
		ev.CompletionSourceID = *row.CompletionSourceID
	}
	return ev
}

func wrapEventStoreErr(err error, msg string) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return apperr.Wrap(err, apperr.KindDependency, public.CodeStoreFailed, msg)
}
