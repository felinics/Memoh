// Package sessionoperator admits customer work and observes independently running turns.
package sessionoperator

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

var _ op.Service = (*Operator)(nil)

// Operator admits customer input and observes turns. Only Runner opens a turn.
type Operator struct {
	pool         db.TenantTransactor
	store        *store.Store
	turns        *store.TurnStore
	enqueue      domain.WakeupHandler
	logger       *slog.Logger
	cursorSealer *pagination.Sealer
	observers    context.Context
	streams      streamHub
	observe      observeHub
}

// New connects the operator to the isolated wakeup queue.
func New(pool db.TenantTransactor, st *store.Store, turns *store.TurnStore, enqueue domain.WakeupHandler, logger *slog.Logger) *Operator {
	if logger == nil {
		logger = slog.Default()
	}
	return &Operator{pool: pool, store: st, turns: turns, enqueue: enqueue, logger: logger}
}

// StopTurn targets a specific message. Losing the RPC stream never calls it.
func (s *Operator) StopTurn(ctx context.Context, tenant, actor uuid.UUID, conversation, message string, failure *string) error {
	key, id, err := s.writeTarget(ctx, tenant, actor, conversation, message)
	if err != nil {
		return err
	}
	reason := domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}
	if failure != nil {
		if strings.TrimSpace(*failure) == "" || strings.ContainsRune(*failure, 0) {
			return turncontrol.Invalid("failure_message", apperr.ViolationInvalidFormat, "expected a nonblank failure message without NUL")
		}
		reason.Kind, reason.Message = domain.FailureKindFailed, *failure
	}
	view, err := s.turns.Inspect(ctx, key)
	if err != nil {
		return controlError(err)
	}
	if !view.Active() || activeTarget(view) == "" {
		return turncontrol.Conflict()
	}
	if view.Cancel == nil {
		err = db.WithinTenantReadOpts(ctx, s.pool, tenant, &db.TxOptions{IsoLevel: db.IsoRepeatableRead}, func(ctx context.Context, r db.Reader) error {
			return s.checkStopTarget(ctx, r, key, view, id)
		})
		if err != nil {
			return controlError(err)
		}
	}
	// Redis checks target/alias match, rejects closing turns, and preserves the first stop reason.
	if err = s.turns.Cancel(ctx, key, id, reason); err != nil {
		return controlError(err)
	}
	return turncontrol.Wake(ctx, s.enqueue, key, domain.WakeupReasonStop)
}

func (s *Operator) checkStopTarget(ctx context.Context, r db.Reader, key store.TurnKey, view store.TurnSnapshot, id string) error {
	current, err := s.store.GetSession(ctx, r, key.TenantID, key.SessionID)
	if turncontrol.MissingSession(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.checkStopHead(ctx, r, current, view, id)
}

func (s *Operator) checkStopHead(ctx context.Context, r db.Reader, current domain.Session, view store.TurnSnapshot, id string) error {
	if view.MessageID == "" {
		if !current.TurnOpen && len(view.Pending) > 0 && view.Pending[0].ExpectedTurnClock < current.TurnClock {
			// A follow-up can outlive its predecessor. Only this head may
			// cross the clock fence, even if Cancel sees a different head.
			head := view.Pending[0]
			in, system, err := turncontrol.DecodeTurnControl(head)
			if id != head.MessageID || err != nil || system || !in.IsFollowUp() {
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
	if err := authctx.AuthorizeTenant(ctx, false, public.PermChatUse); err != nil {
		return err
	}
	ac, _ := authctx.FromContext(ctx)
	if !ac.IsCustomerActor() || ac.TenantID != tenant || ac.ActorID != actor {
		return apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "conversation requires the current customer and tenant")
	}
	return nil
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
