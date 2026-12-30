package sessionoperator

import (
	"context"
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
	return o.ListConversationsFiltered(ctx, pageSize, token, false)
}

// ListConversationsFiltered binds even the opaque cursor to tenant, actor, and archive filter.
func (o *observer) ListConversationsFiltered(ctx context.Context, pageSize int32, token string, includeArchived bool) (op.ConversationPage, error) {
	return o.ListConversationsByParent(ctx, pageSize, token, includeArchived, "")
}

// ListConversationsByParent lists top-level root conversations (when parentConversationID is empty)
// or direct child subagents of parentConversationID.
func (o *observer) ListConversationsByParent(ctx context.Context, pageSize int32, token string, includeArchived bool, parentConversationID string) (op.ConversationPage, error) {
	if err := authorize(ctx, o.tenant, o.actor); err != nil {
		return op.ConversationPage{}, err
	}
	var parentSessionID *public.SessionID
	if parentConversationID != "" {
		pid, err := turncontrol.SessionID(o.tenant, o.actor, parentConversationID)
		if err != nil {
			return op.ConversationPage{}, err
		}
		parentSessionID = &pid
	}
	return o.listConversations(ctx, pageSize, token, true, includeArchived, parentSessionID, parentConversationID)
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

func (o *observer) listConversations(ctx context.Context, pageSize int32, token string, previews, includeArchived bool, parentSessionID *public.SessionID, parentKey string) (op.ConversationPage, error) {
	var result op.ConversationPage
	size, err := pagination.ValidatePageSize(pageSize, pagination.DefaultPageSize, pagination.MaxPageSize)
	if err != nil {
		return result, err
	}
	if err = o.svc.requireStorage(); err != nil {
		return result, err
	}
	sealer := o.svc.cursorSealer
	filterHash := pagination.NewFilterHasher().UUID("actor_id", &o.actor)
	if includeArchived {
		filterHash = filterHash.Bool("include_archived", includeArchived)
	}
	if parentKey != "" {
		filterHash = filterHash.String("parent_conversation_id", parentKey)
	}
	plan, err := pagination.PrepareList(sealer, pagination.ListRequest{
		Procedure:      "/memoh.agentsession.v1.AgentObservationService/ListConversations",
		PrincipalScope: pagination.PrincipalTenant(o.tenant),
		SortField:      "updated_at",
		SortDirection:  pagination.SortDesc,
		CursorKind:     pagination.CursorTime,
		FilterDigest:   filterHash.Hex(),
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
				return o.svc.store.ListOwnedConversationsByParent(ctx, r, o.tenant, o.actor, parentSessionID, before, cur.IsBackward(), plan.Limit, includeArchived)
			},
			func(row store.OwnedConversation) pagination.Cursor {
				return pagination.TimeUUIDCursor(row.UpdatedAt, row.ID.UUID())
			})
		if readErr != nil {
			return readErr
		}
		pageItems = page.Items
		result.Items, readErr = o.summaries(ctx, r, page.Items, previews, includeArchived)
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
		items[i].Waiting = items[i].Waiting && !items[i].TurnOpen
	}
	return nil
}

func (o *observer) summaries(ctx context.Context, r db.Reader, rows []store.OwnedConversation, includePreviews, includeArchived bool) ([]op.ConversationSummary, error) {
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
		var parentConv, rootConv string
		if row.ParentConversationID != nil {
			parentConv = row.ParentConversationID.String()
		}
		if row.RootConversationID != nil {
			rootConv = row.RootConversationID.String()
		}
		sessionType := string(row.SessionType)
		if sessionType == "" {
			sessionType = string(domain.SessionTypeRoot)
		}
		items[i] = op.ConversationSummary{
			ConversationID: row.ConversationID.String(), CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
			TurnClock: row.TurnClock, TurnOpen: row.TurnOpen, Waiting: row.Waiting,
			Title: row.Title, ArchivedAt: row.ArchivedAt,
			SessionType:          sessionType,
			ParentConversationID: parentConv,
			RootConversationID:   rootConv,
		}
	}
	if o.svc != nil && o.svc.store != nil && r != nil {
		if err := o.addSummaryStats(ctx, r, ids, items, includeArchived); err != nil {
			return nil, err
		}
	}
	if !includePreviews {
		return items, nil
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

func (o *observer) addSummaryStats(ctx context.Context, r db.Reader, ids []uuid.UUID, items []op.ConversationSummary, includeArchived bool) error {
	counts, err := o.svc.store.GetSessionChildCounts(ctx, r, o.tenant, o.actor, ids, includeArchived)
	if err != nil {
		return err
	}
	statuses, err := o.svc.store.GetConversationStatusSummaries(ctx, r, o.tenant, o.actor, ids)
	if err != nil {
		return err
	}
	for i, id := range ids {
		items[i].ChildCount = counts[id].ChildCount
		items[i].ActiveChildCount = counts[id].ActiveChildCount
		items[i].LatestOutcome = parseSummaryOutcome(statuses[id].LatestOutcome)
		items[i].HasPendingAsk = statuses[id].HasPendingAsk
	}
	return nil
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
			current, checkErr := o.svc.readQueue(ctx, key)
			if checkErr != nil {
				return op.Conversation{}, checkErr
			}
			if needsHistoryRefresh(live, current) {
				live = current
				continue
			}
			live = current
			page.State.CanAppend = page.State.CanAppend && live.Cancel == nil
		}
		page.State.ConversationID = req.ConversationID
		if readErr == nil {
			if err := o.discoverStops(ctx, &page.State); err != nil {
				return op.Conversation{}, err
			}
		}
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
	snapParams := o.turnSnapshotParams(id)
	if !withHistory && len(req.CheckMessageIDs) == 0 {
		return o.readConversationStateOnly(ctx, snapParams, req.ExpectedRevertClock, live)
	}
	return o.readConversationPage(ctx, snapParams, req, live, withHistory)
}

func (o *observer) turnSnapshotParams(id public.SessionID) store.TurnSnapshotParams {
	return store.TurnSnapshotParams{
		TenantID:        o.tenant,
		SessionID:       id,
		IncludeSettings: true,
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

func (o *observer) readConversationPage(
	ctx context.Context,
	snapParams store.TurnSnapshotParams,
	req op.ConversationRequest,
	live store.TurnSnapshot,
	withHistory bool,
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
		if withHistory {
			page, readErr = o.svc.readPage(ctx, r, snap.Session, req, snap.State.PendingCalls)
		} else {
			// Receipt checks share the state snapshot without fetching conversation text.
			page.RecordedMessageIDs, readErr = o.svc.store.RecordedSourceIDs(ctx, r, o.tenant, snap.Session.ID, req.CheckMessageIDs)
		}
		if readErr != nil {
			return readErr
		}
		page.State, readErr = persistedStateFromSnapshot(snap, live)
		return readErr
	})
	return page, err
}

// Only a pure append preserves the entire sampled queue. An ACK can now
// remove a non-head delivery while the history page is being read.
func needsHistoryRefresh(before, after store.TurnSnapshot) bool {
	// A whole turn may have started and finished between two idle samples.
	if !before.Active() && before.Version != after.Version {
		return true
	}
	if before.MessageID != after.MessageID || (before.Scope == store.ScopeSystem) != (after.Scope == store.ScopeSystem) ||
		len(before.Pending) > len(after.Pending) || after.Version < before.Version {
		return true
	}
	for i, old := range before.Pending {
		if old.Raw != after.Pending[i].Raw || old.MessageID != after.Pending[i].MessageID {
			return true
		}
	}
	return false
}

func activeTarget(live store.TurnSnapshot) string {
	if live.MessageID == "" && len(live.Pending) != 0 {
		if live.Pending[0].Scope == store.ScopeSystem || live.Pending[0].Corrupted {
			return ""
		}
		return live.Pending[0].MessageID
	}
	if live.Scope == store.ScopeSystem {
		return ""
	}
	return live.MessageID
}

// Ack binds a turn to its owner. A system owner can accept input even
// though it has no customer message to watch.
func canAppend(snap store.TurnSnapshotResult, live store.TurnSnapshot) bool {
	return snap.Session.TurnOpen && live.MessageID != "" && live.Cancel == nil
}

func persistedStateFromSnapshot(snap store.TurnSnapshotResult, live store.TurnSnapshot) (op.Observation, error) {
	session, state := snap.Session, snap.State
	var parentConv, rootConv string
	if session.ParentConversationID != nil {
		parentConv = session.ParentConversationID.String()
	}
	if session.RootConversationID != nil {
		rootConv = session.RootConversationID.String()
	}
	sessionType := string(session.SessionType)
	if sessionType == "" {
		sessionType = string(domain.SessionTypeRoot)
	}
	view := op.Observation{
		TurnEvents:  turnEvents(session),
		HistoryHead: historyHead(session), TurnClock: session.TurnClock,
		TurnOpen: session.TurnOpen,
		Stage:    op.Stage(state.Stage), ResumeReason: op.ResumeReason(state.ResumeReason), Tools: observedTools(state.PendingCalls),
		SessionType:          sessionType,
		ParentConversationID: parentConv,
		RootConversationID:   rootConv,
		Title:                session.Title,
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
		view.CanAppend = canAppend(snap, live)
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

func mergeLive(view *op.Observation, key store.TurnKey, actor uuid.UUID, live store.TurnSnapshot, readErr error) error {
	if readErr != nil && !turncontrol.MissingSession(readErr) {
		return readErr
	}
	view.Initialized = readErr == nil
	view.ActiveMessageID = turnview.CustomerMessageID(activeTarget(live))
	for _, pending := range live.Pending {
		in, system, decodeErr := turncontrol.DecodeTurnControl(pending)
		if decodeErr != nil || system {
			continue
		}
		if err := mergePending(view, key, actor, pending, in); err != nil {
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

func mergePending(view *op.Observation, key store.TurnKey, actor uuid.UUID, pending store.TurnControl, in turncontrol.Input) error {
	messageID := turnview.CustomerMessageID(pending.MessageID)
	if messageID == "" {
		return nil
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
	if (in.Text != "" || len(in.Attachments) > 0) && in.ExecutionID == "" && (in.IsFollowUp() || view.TurnClock <= pending.ExpectedTurnClock) {
		view.Pending = append(view.Pending, op.UserMessage{MessageID: messageID, Text: in.Text, Attachments: in.Attachments})
	}
	return nil
}

func applyPhase(view *op.Observation, live store.TurnSnapshot) {
	switch {
	case live.Cancel != nil:
		view.Phase = "cancelling"
	case live.Phase == phaseFailed:
		if !view.Initialized {
			view.Phase = phaseFailed
			view.ErrorCode = "initialization_failed"
		} else if live.InputRejected {
			// The committed outcome belongs to the previous turn, not this input.
			view.Phase = phaseFailed
			view.ErrorCode = "operation_failed"
			view.Outcome = 0
			view.FailureNotice = ""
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
