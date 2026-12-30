// Package sessionoperator admits customer work and observes independently running turns.
package sessionoperator

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/eventbus"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/media"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
	mcppub "github.com/felinics/memoh/v2/server/domains/agentsession/public/mcp"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

var _ op.Service = (*Operator)(nil)

// Operator admits customer input and observes turns. Only Runner opens a turn.
type Operator struct {
	pool               db.TenantTransactor
	store              *store.Store
	turns              *store.TurnStore
	enqueue            domain.WakeupHandler
	logger             *slog.Logger
	cursorSealer       *pagination.Sealer
	providers          managedProviderService
	mcp                mcppub.Service
	events             *eventbus.AgentEventBus
	completionStore    *store.Store
	authorizeAwait     func(context.Context, uuid.UUID, public.SessionID, []eventbuspub.DynamicEventID) error
	now                func() time.Time
	checkBinding       func(context.Context, workspace.WorkspaceID) error
	checkMemberBinding func(context.Context, uuid.UUID, uuid.UUID, workspace.WorkspaceID) error
	mediaStore         *media.Store
	observers          context.Context
	streams            streamHub
	observe            observeHub
}

// New connects the operator to the isolated wakeup queue.
func New(pool db.TenantTransactor, st *store.Store, turns *store.TurnStore, enqueue domain.WakeupHandler, logger *slog.Logger) *Operator {
	if logger == nil {
		logger = slog.Default()
	}
	return &Operator{pool: pool, store: st, turns: turns, enqueue: enqueue, logger: logger}
}

// WithWorkspaceBindingCheck connects first-input admission to the workspace registry.
func (s *Operator) WithWorkspaceBindingCheck(check func(context.Context, workspace.WorkspaceID) error) *Operator {
	s.checkBinding = check
	return s
}

// WithMemberWorkspaceBindingCheck connects workspace selection by managed commands to the workspace registry.
func (s *Operator) WithMemberWorkspaceBindingCheck(check func(context.Context, uuid.UUID, uuid.UUID, workspace.WorkspaceID) error) *Operator {
	s.checkMemberBinding = check
	return s
}

// WithMediaStore attaches optional tenant-isolated object storage for chat attachments.
func (s *Operator) WithMediaStore(store *media.Store) *Operator {
	s.mediaStore = store
	return s
}

// WithEventAwait attaches the dynamic event bus, event authorizer, and clock used by managed `event await`.
func (s *Operator) WithEventAwait(
	events *eventbus.AgentEventBus,
	authorize func(context.Context, uuid.UUID, public.SessionID, []eventbuspub.DynamicEventID) error,
	now func() time.Time,
) *Operator {
	s.events = events
	s.authorizeAwait = authorize
	s.now = now
	return s
}

// WithCompletionReadStore attaches a store clone enabled for completion watermark
// reconciliation without granting worker turn execution authority to Operator.
func (s *Operator) WithCompletionReadStore(st *store.Store) *Operator {
	s.completionStore = st
	return s
}

// StopTurn targets a specific message. Losing the RPC stream never calls it.
func (s *Operator) StopTurn(ctx context.Context, tenant, actor uuid.UUID, conversation, message string, failure *string) error {
	key, id, err := s.writeTarget(ctx, tenant, actor, conversation, message)
	if err != nil {
		return err
	}
	reason, err := parseStopReason(failure)
	if err != nil {
		return err
	}
	return s.stopMessage(ctx, key, id, reason, nil)
}

// StopTurnTarget cancels or explicitly fails one parked or active turn identified by revision and turn clock.
func (s *Operator) StopTurnTarget(ctx context.Context, tenant, actor uuid.UUID, conversation string, target op.TurnTarget, failure *string) error {
	id, err := authorizedSessionID(ctx, tenant, actor, conversation)
	if err != nil {
		return err
	}
	if target.RevertClock < 0 {
		return turncontrol.Invalid("target_turn.revert_clock", apperr.ViolationMinValue, "revert clock must be non-negative")
	}
	if target.TurnClock < 1 {
		return turncontrol.Invalid("target_turn.turn_clock", apperr.ViolationMinValue, "turn clock must be positive")
	}
	reason, err := parseStopReason(failure)
	if err != nil {
		return err
	}
	if s == nil || s.turns == nil || s.enqueue == nil {
		return coordinationUnavailable()
	}
	if err = s.requireStorage(); err != nil {
		return err
	}
	key := store.TurnKey{TenantID: tenant, SessionID: id}
	view, err := s.turns.Inspect(ctx, key)
	if err != nil {
		return controlError(err)
	}
	var auth store.TurnCancelAuth
	if err = db.WithinTenantReadOpts(ctx, s.pool, tenant, &db.TxOptions{IsoLevel: db.IsoRepeatableRead}, func(ctx context.Context, r db.Reader) error {
		var checkErr error
		auth, checkErr = s.checkStopTurnTarget(ctx, r, key, target, view)
		return checkErr
	}); err != nil {
		return controlError(err)
	}
	stopID := "target:" + strconv.FormatInt(target.RevertClock, 10) + ":" + strconv.FormatInt(target.TurnClock, 10)
	if err = s.turns.CancelTurn(ctx, key, store.TurnTarget{
		RevertClock: target.RevertClock,
		TurnClock:   target.TurnClock,
	}, auth, stopID, reason); err != nil {
		return controlError(err)
	}
	return turncontrol.Wake(ctx, s.enqueue, key, domain.WakeupReasonStop)
}

// A managed stop is fenced to the already verified execution's session.
func (s *Operator) stopMessage(ctx context.Context, key store.TurnKey, id string, reason domain.CompletedFailurePayload, expected *domain.SessionFence) error {
	view, err := s.turns.Inspect(ctx, key)
	if err != nil {
		return controlError(err)
	}
	if !view.Active() || activeTarget(view) == "" {
		return turncontrol.Conflict()
	}
	if expected != nil || view.Cancel == nil {
		err = db.WithinTenantReadOpts(ctx, s.pool, key.TenantID, &db.TxOptions{IsoLevel: db.IsoRepeatableRead}, func(ctx context.Context, r db.Reader) error {
			return s.checkStopTarget(ctx, r, key, view, id, expected)
		})
		if err != nil {
			return controlError(err)
		}
	}
	// Redis checks target/alias match, rejects closing turns, and preserves the first stop reason.
	if err = s.turns.Cancel(ctx, key, id, reason); err != nil {
		return controlError(err)
	}
	err = turncontrol.Wake(ctx, s.enqueue, key, domain.WakeupReasonStop)
	if expected != nil && err != nil {
		return managedAskUnknown()
	}
	return err
}

func parseStopReason(failure *string) (domain.CompletedFailurePayload, error) {
	reason := domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}
	if failure == nil {
		return reason, nil
	}
	if strings.TrimSpace(*failure) == "" || strings.ContainsRune(*failure, 0) {
		return domain.CompletedFailurePayload{}, turncontrol.Invalid("failure_message", apperr.ViolationInvalidFormat, "expected a nonblank failure message without NUL")
	}
	reason.Kind, reason.Message = domain.FailureKindFailed, *failure
	return reason, nil
}

func (s *Operator) checkStopTarget(ctx context.Context, r db.Reader, key store.TurnKey, view store.TurnSnapshot, id string, expected *domain.SessionFence) error {
	current, err := s.store.GetSession(ctx, r, key.TenantID, key.SessionID)
	if expected == nil && turncontrol.MissingSession(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if expected != nil && current.Fence() != *expected {
		return turncontrol.Conflict()
	}
	if view.Cancel != nil {
		return nil
	}
	return s.checkStopHead(ctx, r, current, view, id)
}

func (s *Operator) checkStopTurnTarget(ctx context.Context, r db.Reader, key store.TurnKey, target op.TurnTarget, view store.TurnSnapshot) (store.TurnCancelAuth, error) {
	current, err := s.store.GetSession(ctx, r, key.TenantID, key.SessionID)
	if turncontrol.MissingSession(err) {
		return store.TurnCancelAuth{}, turncontrol.Conflict()
	}
	if err != nil {
		return store.TurnCancelAuth{}, err
	}
	return s.checkStopTurnTargetHead(ctx, r, current, target, view)
}

func (s *Operator) checkStopTurnTargetHead(ctx context.Context, r db.Reader, current domain.Session, target op.TurnTarget, view store.TurnSnapshot) (store.TurnCancelAuth, error) {
	if current.RevertClock != target.RevertClock {
		return store.TurnCancelAuth{}, turncontrol.Conflict()
	}
	if current.TurnOpen {
		return s.checkStopOpenTurnTarget(ctx, r, current, target, view)
	}
	return s.checkStopParkedTurnTarget(ctx, r, current, target, view)
}

func (s *Operator) checkStopOpenTurnTarget(ctx context.Context, r db.Reader, current domain.Session, target op.TurnTarget, view store.TurnSnapshot) (store.TurnCancelAuth, error) {
	var auth store.TurnCancelAuth
	if current.SystemOriginTurnClock != nil {
		origin := *current.SystemOriginTurnClock
		if origin <= 0 || origin > current.TurnClock || target.TurnClock < origin || target.TurnClock > current.TurnClock {
			return store.TurnCancelAuth{}, turncontrol.Conflict()
		}
		auth = store.TurnCancelAuth{
			ObservedCurrent:  view.MessageID,
			TurnOpen:         true,
			IsSystemTurn:     true,
			OriginTurnClock:  origin,
			CurrentTurnClock: current.TurnClock,
		}
	} else {
		// Fail closed if an internal system execution lacks its persisted origin turn clock.
		if view.Scope == store.ScopeSystem || store.IsInternalID(view.MessageID) || target.TurnClock != current.TurnClock {
			return store.TurnCancelAuth{}, turncontrol.Conflict()
		}
		auth = store.TurnCancelAuth{
			ObservedCurrent:  view.MessageID,
			TurnOpen:         true,
			IsSystemTurn:     false,
			OriginTurnClock:  current.TurnClock,
			CurrentTurnClock: current.TurnClock,
		}
	}
	if len(view.Pending) != 0 {
		return auth, nil
	}
	state, err := turncontrol.StateAtHeadLocked(ctx, s.store, r, current)
	if err != nil {
		return store.TurnCancelAuth{}, err
	}
	if turncontrol.Completed(state.AtSafePoint()) {
		return store.TurnCancelAuth{}, turncontrol.Conflict()
	}
	return auth, nil
}

func (s *Operator) checkStopParkedTurnTarget(ctx context.Context, r db.Reader, current domain.Session, target op.TurnTarget, view store.TurnSnapshot) (store.TurnCancelAuth, error) {
	if current.TurnClock != target.TurnClock {
		return store.TurnCancelAuth{}, turncontrol.Conflict()
	}
	state, err := turncontrol.StateAtHeadLocked(ctx, s.store, r, current)
	if err != nil {
		return store.TurnCancelAuth{}, err
	}
	if !turncontrol.HasParkedAwait(state) {
		if current.RevertClock == 0 && current.TurnClock == 1 && current.HeadCommitIndex == 1 {
			if pending, pendErr := s.store.HasPendingSubagentStart(ctx, r, current); pendErr != nil {
				return store.TurnCancelAuth{}, pendErr
			} else if pending {
				return store.TurnCancelAuth{
					ObservedCurrent:  view.MessageID,
					TurnOpen:         false,
					IsSystemTurn:     false,
					OriginTurnClock:  current.TurnClock,
					CurrentTurnClock: current.TurnClock,
				}, nil
			}
		}
		return store.TurnCancelAuth{}, turncontrol.Conflict()
	}
	return store.TurnCancelAuth{
		ObservedCurrent:  view.MessageID,
		TurnOpen:         false,
		IsSystemTurn:     false,
		OriginTurnClock:  current.TurnClock,
		CurrentTurnClock: current.TurnClock,
	}, nil
}

func (s *Operator) checkStopHead(ctx context.Context, r db.Reader, current domain.Session, view store.TurnSnapshot, id string) error {
	if view.MessageID == "" {
		if !current.TurnOpen && len(view.Pending) > 0 && view.Pending[0].ExpectedTurnClock < current.TurnClock {
			if !canStopAcrossTurns(view.Pending[0], id, current.RevertClock) {
				return turncontrol.Conflict()
			}
		}
		return nil
	}
	if !current.TurnOpen {
		return turncontrol.Conflict()
	}
	// The worker consumes queued controls before checking the terminal head.
	// Cancel still checks the original target or a joined alias atomically.
	if len(view.Pending) != 0 {
		return nil
	}
	state, err := turncontrol.StateAtHeadLocked(ctx, s.store, r, current)
	if err != nil {
		return err
	}
	if turncontrol.Completed(state.AtSafePoint()) {
		return turncontrol.Conflict()
	}
	return nil
}

// Only the inspected customer head may cross the turn fence. A follow-up
// can outlive its predecessor; form creation belongs to a history revision.
func canStopAcrossTurns(head store.TurnControl, id string, revertClock int64) bool {
	in, system, err := turncontrol.DecodeTurnControl(head)
	if id != head.MessageID || err != nil || system {
		return false
	}
	if in.IsFollowUp() {
		return true
	}
	cmd := in.Command
	return cmd != nil && cmd.Kind == turncontrol.CommandCreateAsk && cmd.CreateAsk.ExpectedRevertClock == revertClock
}

func coordinationUnavailable() error {
	return apperr.New(apperr.KindPrecondition, public.CodeStoreFailed, "turn coordination is not configured")
}

func missingEmitter() error {
	return turncontrol.Invalid("emit", apperr.ViolationRequired, "stream callback is required")
}

func (s *Operator) requireStorage() error {
	if s == nil || s.pool == nil || s.store == nil {
		return apperr.New(apperr.KindPrecondition, public.CodeStoreFailed, "conversation storage is not configured")
	}
	return nil
}

func authorize(ctx context.Context, tenant, actor uuid.UUID) error {
	if err := authctx.AuthorizeTenant(ctx, true, public.PermChatUse); err != nil {
		return err
	}
	ac, _ := authctx.FromContext(ctx)
	if !isChatPrincipal(ac) || ac.TenantID != tenant || ac.ActorID != actor {
		return apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "conversation requires the current principal and tenant")
	}
	return nil
}

func isChatPrincipal(ac authctx.AuthContext) bool {
	if ac.IsCustomerActor() {
		return true
	}
	return ac.Plane == authctx.PlaneMachine && ac.CredentialKind == authctx.CredentialTenantAPIKey && ac.ActorID != uuid.Nil()
}

// Derive the only session the customer may access before any queue or history I/O.
func authorizedSessionID(ctx context.Context, tenant, actor uuid.UUID, conversation string) (public.SessionID, error) {
	if err := authorize(ctx, tenant, actor); err != nil {
		return public.SessionID{}, err
	}
	return turncontrol.SessionID(tenant, actor, conversation)
}

func (s *Operator) target(ctx context.Context, tenant, actor uuid.UUID, conversation, message string) (store.TurnKey, string, error) {
	id, err := authorizedSessionID(ctx, tenant, actor, conversation)
	if err != nil {
		return store.TurnKey{}, "", err
	}
	messageID, err := uuid.Parse(message)
	if err != nil || messageID == uuid.Nil() {
		return store.TurnKey{}, "", turncontrol.Invalid("message_id", apperr.ViolationInvalidFormat, "expected a nonzero message UUID")
	}
	if s == nil || s.turns == nil {
		return store.TurnKey{}, "", coordinationUnavailable()
	}
	return store.TurnKey{TenantID: tenant, SessionID: id}, messageID.String(), nil
}

func (s *Operator) writeTarget(ctx context.Context, tenant, actor uuid.UUID, conversation, message string) (store.TurnKey, string, error) {
	key, id, err := s.target(ctx, tenant, actor, conversation, message)
	if err != nil {
		return store.TurnKey{}, "", err
	}
	if s.enqueue == nil {
		return store.TurnKey{}, "", coordinationUnavailable()
	}
	return key, id, s.requireStorage()
}

func controlError(err error) error {
	if errors.Is(err, store.ErrTurnConflict) {
		return turncontrol.Conflict()
	}
	if errors.Is(err, store.ErrTurnQueueFull) {
		return apperr.New(apperr.KindResourceExhausted, public.CodeTurnQueueFull, "too many pending controls queued for this turn")
	}
	return err
}

func subscriptionError(err error) error {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if _, ok := errors.AsType[*apperr.Error](err); ok {
		return err
	}
	return apperr.Wrap(err, apperr.KindDependency, public.CodeStoreFailed, "turn coordination subscription unavailable")
}
