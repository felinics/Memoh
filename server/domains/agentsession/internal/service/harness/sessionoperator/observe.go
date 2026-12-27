package sessionoperator

import (
	"context"
	"encoding/json/v2"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turnview"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

// An observer remembers the scope, not the credentials used to obtain it.
type observer struct {
	svc           *Operator
	tenant, actor uuid.UUID
}

// WithCursorSealer binds the platform's shared keyring during module assembly.
func (s *Operator) WithCursorSealer(sealer *pagination.Sealer) *Operator {
	s.cursorSealer = sealer
	return s
}

// Observer accepts only the customer identified by the authenticated request.
func (s *Operator) Observer(ctx context.Context, tenant, actor uuid.UUID) (op.Observer, error) {
	if err := authorize(ctx, tenant, actor); err != nil {
		return nil, err
	}
	return &observer{svc: s, tenant: tenant, actor: actor}, nil
}

// ListConversations binds even the opaque cursor to both the tenant and actor.
func (o *observer) ListConversations(ctx context.Context, pageSize int32, token string) (op.ConversationPage, error) {
	var result op.ConversationPage
	if err := authorize(ctx, o.tenant, o.actor); err != nil {
		return result, err
	}
	size, err := pagination.ValidatePageSize(pageSize, pagination.DefaultPageSize, pagination.MaxPageSize)
	if err != nil {
		return result, err
	}
	if err = o.svc.requireStorage(); err != nil {
		return result, err
	}
	sealer := o.svc.cursorSealer
	plan, err := pagination.PrepareList(sealer, pagination.ListRequest{
		Procedure:      "/memoh.agentsession.v1.AgentObservationService/ListConversations",
		PrincipalScope: pagination.PrincipalTenant(o.tenant),
		SortField:      "updated_at",
		SortDirection:  pagination.SortDesc,
		CursorKind:     pagination.CursorTime,
		FilterDigest:   pagination.NewFilterHasher().UUID("actor_id", &o.actor).Hex(),
		PageSize:       size,
		PageToken:      token,
	})
	if err != nil {
		return result, err
	}
	var pageItems []store.OwnedConversation
	err = o.svc.pool.WithinTenantRead(ctx, o.tenant, func(ctx context.Context, r db.Reader) error {
		page, readErr := pagination.FetchPage(ctx, sealer, plan,
			func(ctx context.Context, cur *pagination.Cursor) ([]store.OwnedConversation, error) {
				var before *store.SessionCursor
				if cur != nil {
					before = &store.SessionCursor{UpdatedAt: *cur.Time, ID: public.SessionIDFromUUID(*cur.UUID)}
				}
				return o.svc.store.ListOwnedConversations(ctx, r, o.tenant, o.actor, before, cur.IsBackward(), plan.Limit)
			},
			func(row store.OwnedConversation) pagination.Cursor {
				return pagination.TimeUUIDCursor(row.UpdatedAt, row.ID.UUID())
			})
		if readErr != nil {
			return readErr
		}
		pageItems = page.Items
		result.Items, readErr = o.summaries(ctx, r, page.Items)
		result.NextPageToken, result.PrevPageToken = page.NextPageToken, page.PrevPageToken
		return readErr
	})
	if err != nil {
		return op.ConversationPage{}, err
	}
	if err = o.markActiveConversations(ctx, result.Items, pageItems); err != nil {
		return op.ConversationPage{}, err
	}
	return result, nil
}

// BindObservationDrain cancels live subscriptions, not accepted turns.
func (s *Operator) BindObservationDrain() context.CancelFunc {
	lifetime, cancel := context.WithCancel(context.Background())
	s.observers = lifetime
	return cancel
}

func (s *Operator) observationContext(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	if s.observers == nil {
		return ctx, cancel
	}
	if s.observers.Err() != nil {
		cancel()
		return ctx, cancel
	}
	stop := context.AfterFunc(s.observers, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

// Observe subscribes before the initial read. Signals, including reconnection,
// invalidate the view; none of their contents are forwarded to the customer.
func (o *observer) Observe(ctx context.Context, conversation string, emit func(op.Observation) error) error {
	id, err := authorizedSessionID(ctx, o.tenant, o.actor, conversation)
	if err != nil {
		return err
	}
	if o.svc == nil || o.svc.turns == nil {
		return coordinationUnavailable()
	}
	ctx, cancel := o.svc.observationContext(ctx)
	defer cancel()
	if err = ctx.Err(); err != nil {
		return err
	}
	if emit == nil {
		return missingEmitter()
	}
	if err = o.svc.requireStorage(); err != nil {
		return err
	}
	key := store.TurnKey{TenantID: o.tenant, SessionID: id}
	return o.observeShared(ctx, key, conversation, emit)
}

// State reads the same snapshot served by Observe without opening a subscription.
func (o *observer) State(ctx context.Context, conversation string) (op.Observation, error) {
	id, err := authorizedSessionID(ctx, o.tenant, o.actor, conversation)
	if err != nil {
		return op.Observation{}, err
	}
	if err = o.svc.requireStorage(); err != nil {
		return op.Observation{}, err
	}
	return o.snapshot(ctx, store.TurnKey{TenantID: o.tenant, SessionID: id}, conversation)
}

func (o *observer) markActiveConversations(ctx context.Context, items []op.ConversationSummary, rows []store.OwnedConversation) error {
	if o.svc.turns == nil || len(rows) == 0 {
		return nil
	}
	ids := make([]uuid.UUID, len(rows))
	for i, row := range rows {
		ids[i] = row.ID.UUID()
	}
	active, err := o.svc.turns.ActiveSessions(ctx, o.tenant, ids)
	if err != nil {
		return err
	}
	for i, id := range ids {
		items[i].TurnOpen = items[i].TurnOpen || active[id]
	}
	return nil
}

func (o *observer) summaries(ctx context.Context, r db.Reader, rows []store.OwnedConversation) ([]op.ConversationSummary, error) {
	// A directory entry never grants access to an arbitrary session, even
	// if the stored mapping is corrupt. Verify before fetching any text.
	ids := make([]uuid.UUID, len(rows))
	items := make([]op.ConversationSummary, len(rows))
	for i, row := range rows {
		derived, deriveErr := turncontrol.SessionID(o.tenant, o.actor, row.ConversationID.String())
		if deriveErr != nil || derived != row.ID {
			return nil, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "invalid conversation mapping")
		}
		ids[i] = derived.UUID()
		items[i] = op.ConversationSummary{
			ConversationID: row.ConversationID.String(), CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
			TurnClock: row.TurnClock, TurnOpen: row.TurnOpen,
		}
	}
	previews, err := o.svc.store.ConversationPreviews(ctx, r, o.tenant, o.actor, ids)
	if err != nil {
		return nil, err
	}
	for i, id := range ids {
		items[i].Preview = previews[id]
	}
	return items, nil
}

func historyHead(session domain.Session) op.HistoryHead {
	return op.HistoryHead{RevertClock: session.RevertClock, HeadCommitIndex: session.HeadCommitIndex}
}

// Pin the header and all dependent queries to the same revision and head.
func (o *observer) read(ctx context.Context, id public.SessionID, expected *int64, load func(context.Context, db.Reader, domain.Session) error) error {
	if expected != nil && *expected < 0 {
		return turncontrol.Invalid("expected_revert_clock", apperr.ViolationMinValue, "revert clock must be non-negative")
	}
	if err := o.svc.requireStorage(); err != nil {
		return err
	}
	return db.WithinTenantReadOpts(ctx, o.svc.pool, o.tenant, &db.TxOptions{IsoLevel: db.IsoRepeatableRead}, func(ctx context.Context, r db.Reader) error {
		session, err := o.svc.store.GetSession(ctx, r, o.tenant, id)
		if err != nil {
			return err
		}
		if expected != nil && *expected != session.RevertClock {
			return apperr.New(apperr.KindConflict, public.CodeClockConflict, "conversation history changed")
		}
		return load(ctx, r, session)
	})
}

// Read the queue before the PG snapshot. An ACK may follow a commit, never precede it.
func (s *Operator) readQueue(ctx context.Context, key store.TurnKey) (store.TurnSnapshot, error) {
	if s.turns == nil {
		return store.TurnSnapshot{}, nil
	}
	return s.turns.Inspect(ctx, key)
}

func (o *observer) snapshot(ctx context.Context, key store.TurnKey, conversation string) (op.Observation, error) {
	page, err := o.conversation(ctx, key, op.ConversationRequest{ConversationID: conversation}, false)
	return page.State, err
}

// The index includes trailing work up to its own snapshot. Keep it, the receipts
// and the projected state in one repeatable read, even on a conditional refresh.
func (o *observer) conversation(ctx context.Context, key store.TurnKey, req op.ConversationRequest, withHistory bool) (op.Conversation, error) {
	live, err := o.svc.readQueue(ctx, key)
	if err != nil {
		return op.Conversation{}, err
	}
	for range 2 {
		page, readErr := o.readConversation(ctx, key.SessionID, req, withHistory, live)
		if readErr == nil && o.svc.turns != nil && (live.Active() || page.State.TurnOpen || live.Phase == phaseFailed) {
			current, confirmed, checkErr := o.svc.confirmActivity(ctx, key, live)
			if checkErr != nil {
				return op.Conversation{}, checkErr
			}
			if needsHistoryRefresh(live, current) {
				live = current
				continue
			}
			live = current
			page.State.CanAppend = page.State.CanAppend && confirmed
		}
		page.State.ConversationID = req.ConversationID
		if mergeErr := mergeLive(&page.State, key, o.actor, live, readErr); mergeErr != nil {
			return op.Conversation{}, mergeErr
		}
		return page, nil
	}
	// Neither read found a stable queue owner. The observer supplied no
	// stale write fence; retrying this read is safe even during handoff.
	return op.Conversation{}, apperr.New(apperr.KindDependency, public.CodeStoreFailed, "conversation changed during read").WithRetryable(true)
}

func (o *observer) readConversation(ctx context.Context, id public.SessionID, req op.ConversationRequest, withHistory bool, live store.TurnSnapshot) (op.Conversation, error) {
	if req.ExpectedRevertClock != nil && *req.ExpectedRevertClock < 0 {
		return op.Conversation{}, turncontrol.Invalid("expected_revert_clock", apperr.ViolationMinValue, "revert clock must be non-negative")
	}
	if err := o.svc.requireStorage(); err != nil {
		return op.Conversation{}, err
	}
	snapParams := o.turnSnapshotParams(id, live)
	if !withHistory {
		return o.readConversationStateOnly(ctx, snapParams, req.ExpectedRevertClock, live)
	}
	return o.readConversationWithHistory(ctx, snapParams, req, live)
}

func (o *observer) turnSnapshotParams(id public.SessionID, live store.TurnSnapshot) store.TurnSnapshotParams {
	openingID := ""
	if live.Stop == nil && observedMessageID(live.MessageID) != "" {
		openingID = live.MessageID
	}
	return store.TurnSnapshotParams{
		TenantID:         o.tenant,
		SessionID:        id,
		IncludeSettings:  true,
		OpeningMessageID: openingID,
	}
}

func (o *observer) readConversationStateOnly(
	ctx context.Context,
	snapParams store.TurnSnapshotParams,
	expectedRevertClock *int64,
	live store.TurnSnapshot,
) (op.Conversation, error) {
	var snap store.TurnSnapshotResult
	err := db.SingleTenantRead(ctx, o.svc.pool, o.tenant, func(ctx context.Context, r db.Reader) error {
		var readErr error
		snap, readErr = o.svc.store.GetTurnSnapshot(ctx, r, snapParams)
		return readErr
	})
	if err != nil {
		return op.Conversation{}, err
	}
	if expectedRevertClock != nil && *expectedRevertClock != snap.Session.RevertClock {
		return op.Conversation{}, apperr.New(apperr.KindConflict, public.CodeClockConflict, "conversation history changed")
	}
	state, err := persistedStateFromSnapshot(snap, live)
	if err != nil {
		return op.Conversation{}, err
	}
	return op.Conversation{State: state}, nil
}

func (o *observer) readConversationWithHistory(
	ctx context.Context,
	snapParams store.TurnSnapshotParams,
	req op.ConversationRequest,
	live store.TurnSnapshot,
) (op.Conversation, error) {
	var page op.Conversation
	err := db.WithinTenantReadOpts(ctx, o.svc.pool, o.tenant, &db.TxOptions{IsoLevel: db.IsoRepeatableRead}, func(ctx context.Context, r db.Reader) error {
		snap, readErr := o.svc.store.GetTurnSnapshot(ctx, r, snapParams)
		if readErr != nil {
			return readErr
		}
		if req.ExpectedRevertClock != nil && *req.ExpectedRevertClock != snap.Session.RevertClock {
			return apperr.New(apperr.KindConflict, public.CodeClockConflict, "conversation history changed")
		}
		if req.Before != nil && req.Before.CommitIndex > snap.Session.HeadCommitIndex {
			return turncontrol.Invalid("before", apperr.ViolationOutOfRange, "position outside conversation")
		}
		page, readErr = o.svc.readPage(ctx, r, snap.Session, req, snap.State.PendingCalls)
		if readErr != nil {
			return readErr
		}
		page.State, readErr = persistedStateFromSnapshot(snap, live)
		return readErr
	})
	return page, err
}

func (s *Operator) confirmActivity(ctx context.Context, key store.TurnKey, live store.TurnSnapshot) (store.TurnSnapshot, bool, error) {
	if !live.Active() {
		view, err := s.readQueue(ctx, key)
		return view, false, err
	}
	target, stop, err := s.turns.Target(ctx, key)
	if err != nil {
		return store.TurnSnapshot{}, false, err
	}
	view, confirmed := confirmOwner(live, target, stop)
	// Finish can leave a successor queued. A new stop can follow an enqueue.
	// In both cases take the entire live view from one Redis read.
	if !view.Active() || stop != nil && live.Stop == nil {
		view, err = s.readQueue(ctx, key)
	}
	return view, confirmed, err
}

// A different target or removal from the FIFO can put an input in history
// after the first read. Refresh the page and its receipts together, once.
func needsHistoryRefresh(before, after store.TurnSnapshot) bool {
	// A whole turn may have started and finished between two idle samples.
	if !before.Active() && before.Version != after.Version {
		return true
	}
	return activeTarget(before) != activeTarget(after) || len(before.Pending) > 0 &&
		(len(after.Pending) == 0 || before.Pending[0].MessageID != after.Pending[0].MessageID)
}

func activeTarget(live store.TurnSnapshot) string {
	if live.MessageID == "" && len(live.Pending) != 0 {
		return live.Pending[0].MessageID
	}
	return live.MessageID
}

// A command may have finished and a different turn opened before the PG read.
func confirmOwner(live store.TurnSnapshot, target string, stop *domain.CompletedFailurePayload) (store.TurnSnapshot, bool) {
	if target != activeTarget(live) {
		return store.TurnSnapshot{}, false
	}
	live.Stop = stop
	return live, live.MessageID != "" && live.Stop == nil
}

// Only Ack sets MessageID. Joined inputs keep the opening message as owner,
// even after a completed response. A control can own a turn but is not input.
func (s *Operator) canAppend(ctx context.Context, r db.Reader, session domain.Session, live store.TurnSnapshot) (bool, error) {
	if !session.TurnOpen || live.Stop != nil || observedMessageID(live.MessageID) == "" {
		return false, nil
	}
	opening, found, err := s.store.FindInput(ctx, r, session.TenantID, session.ID, live.MessageID)
	if err != nil || !found {
		return false, err
	}
	_, user := opening.Payload.(domain.UserMessagePayload)
	return user, nil
}

func persistedStateFromSnapshot(snap store.TurnSnapshotResult, live store.TurnSnapshot) (op.Observation, error) {
	session, state := snap.Session, snap.State
	view := op.Observation{
		HistoryHead: historyHead(session), TurnClock: session.TurnClock,
		TurnOpen: session.TurnOpen,
		Stage:    op.Stage(state.Stage), ResumeReason: op.ResumeReason(state.ResumeReason), Tools: observedTools(state.PendingCalls),
	}
	settings, ok := snap.Settings.Payload.(domain.LlmSettingsSnapshotPayload)
	if !snap.HasSettings || !ok {
		return op.Observation{}, apperr.New(apperr.KindPrecondition, public.CodeInvalidPayload, "missing conversation settings")
	}
	view.Settings = observedSettings(settings)
	if p, ok := snap.Usage.Payload.(domain.ProviderRequestLogPayload); snap.HasUsage && ok {
		view.LatestUsage = observedUsage(p)
	}
	// Until the queue and the execution have settled, a terminal PG head may
	// still belong to the preceding turn. Its outcome remains in history.
	if view.TurnOpen || live.Active() {
		if session.TurnOpen && live.Stop == nil && observedMessageID(live.MessageID) != "" && snap.OpeningInput != nil {
			_, view.CanAppend = snap.OpeningInput.Payload.(domain.UserMessagePayload)
		}
		return view, nil
	}
	switch state.AtSafePoint().Stage {
	case domain.StateStageCompletedSuccess:
		view.Outcome = op.OutcomeSuccess
	case domain.StateStageCompletedFailure:
		if err := applyFailureFromGroup(snap.StateGroup, &view); err != nil {
			return op.Observation{}, err
		}
	default:
		// In-progress stages have no final outcome.
	}
	return view, nil
}

func applyFailureFromGroup(group []domain.CommitRecord, view *op.Observation) error {
	var (
		failure domain.CompletedFailurePayload
		found   bool
		notice  string
	)
	for _, part := range group {
		switch p := part.Payload.(type) {
		case domain.CompletedFailurePayload:
			failure = p
			found = true
		case domain.FailureNoticePayload:
			if notice == "" {
				notice = p.Message
			}
		}
	}
	if !found {
		return apperr.New(apperr.KindInternal, public.CodeInvalidPayload, "missing conversation outcome")
	}
	view.Outcome = turnview.FailureOutcome(failure)
	view.ErrorCode = turnview.ErrorCode(view.Outcome)
	view.FailureNotice = notice
	return nil
}

// Internal wakeups and event deliveries may use composite IDs. Only a customer
// UUID can be passed back to WatchTurn or used to cancel a submission.
func observedMessageID(value string) string {
	if id, err := uuid.Parse(value); err == nil && id != uuid.Nil() {
		return id.String()
	}
	return ""
}

func mergeLive(view *op.Observation, key store.TurnKey, actor uuid.UUID, live store.TurnSnapshot, readErr error) error {
	if readErr != nil && !turncontrol.MissingSession(readErr) {
		return readErr
	}
	view.Initialized = readErr == nil
	view.ActiveMessageID = observedMessageID(activeTarget(live))
	for _, pending := range live.Pending {
		if err := mergePending(view, key, actor, pending); err != nil {
			return err
		}
	}
	applyPhase(view, live)
	if readErr != nil && view.Settings.ProviderID.IsZero() && view.Phase != phaseFailed {
		return readErr
	}
	view.TurnOpen = view.TurnOpen || live.Active()
	return nil
}

func mergePending(view *op.Observation, key store.TurnKey, actor uuid.UUID, pending store.TurnControl) error {
	messageID := observedMessageID(pending.MessageID)
	if messageID == "" {
		return nil
	}
	var in turncontrol.Input
	if err := json.Unmarshal([]byte(pending.Payload), &in); err != nil {
		return apperr.Wrap(err, apperr.KindInternal, public.CodeInvalidPayload, "invalid pending conversation input")
	}
	if in.Settings != nil {
		id, err := turncontrol.SessionID(key.TenantID, actor, in.Conversation.String())
		if err != nil || in.Actor != actor || id != key.SessionID {
			return apperr.New(apperr.KindNotFound, public.CodeSessionNotFound, "conversation not found")
		}
		if !view.Initialized {
			view.Settings = observedSettings(*in.Settings)
		}
	}
	if in.Text != "" && (in.IsFollowUp() || view.TurnClock <= pending.ExpectedTurnClock) {
		view.Pending = append(view.Pending, op.UserMessage{MessageID: messageID, Text: in.Text})
	}
	return nil
}

func applyPhase(view *op.Observation, live store.TurnSnapshot) {
	switch {
	case live.Stop != nil:
		view.Phase = "cancelling"
	case live.Phase == phaseFailed:
		view.Phase = phaseFailed
		if !view.Initialized {
			view.ErrorCode = "initialization_failed"
		} else if view.ErrorCode == "" {
			view.ErrorCode = "operation_failed"
		}
	case live.Running:
		switch live.Phase {
		case "streaming", "executing", "compacting":
			view.Phase = live.Phase
		default:
			view.Phase = "running"
		}
	case live.Active():
		view.Phase = "queued"
	}
}
