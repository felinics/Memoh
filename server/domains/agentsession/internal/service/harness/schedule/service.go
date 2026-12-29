// Package schedule manages customer-owned conversation schedules and their due inputs.
package schedule

import (
	"context"
	"errors"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
	timing "github.com/felinics/memoh/v2/server/kernel/schedule"
)

// Service needs only the tenant database and directory cursor keys, not turn coordination.
type Service struct {
	pool         db.TenantTransactor
	store        *store.Store
	cursorSealer *pagination.Sealer
}

func New(pool db.TenantTransactor, st *store.Store, sealer *pagination.Sealer) *Service {
	return &Service{pool: pool, store: st, cursorSealer: sealer}
}

// ChangeSchedule accepts a logical request ID, not a transport attempt ID.
func (s *Service) ChangeSchedule(ctx context.Context, conversation, request uuid.UUID, change domain.ScheduleChange) (domain.Schedule, error) {
	target, err := s.scheduleTarget(ctx, conversation)
	if err != nil {
		return domain.Schedule{}, err
	}
	return s.change(ctx, target, request, change)
}

// ChangeManaged uses the execution's verified conversation, never a customer
// credential. The store checks its revision under the lock before replay.
func (s *Service) ChangeManaged(ctx context.Context, target store.ScheduleTarget, request uuid.UUID, change domain.ScheduleChange) (domain.Schedule, error) {
	if err := s.validateManagedTarget(target); err != nil {
		return domain.Schedule{}, err
	}
	return s.change(ctx, target, request, change)
}

func (s *Service) change(ctx context.Context, target store.ScheduleTarget, request uuid.UUID, change domain.ScheduleChange) (domain.Schedule, error) {
	var result domain.Schedule
	err := s.pool.WithinTenantTx(ctx, target.Tenant, nil, func(ctx context.Context, tx db.Tx) error {
		var writeErr error
		result, writeErr = s.store.ChangeSchedule(ctx, tx, target, request, change)
		return writeErr
	})
	if err != nil {
		return domain.Schedule{}, scheduleError(err)
	}
	return result, nil
}

func (s *Service) customer(ctx context.Context) (authctx.AuthContext, error) {
	if err := authctx.AuthorizeTenant(ctx, true, public.PermChatUse); err != nil {
		return authctx.AuthContext{}, err
	}
	ac, _ := authctx.FromContext(ctx)
	if !isChatPrincipal(ac) {
		return authctx.AuthContext{}, apperr.New(apperr.KindPermissionDenied, authctx.CodeCustomerOnly, "customer actor or tenant key required")
	}
	if err := s.requireStorage(); err != nil {
		return authctx.AuthContext{}, err
	}
	return ac, nil
}

func isChatPrincipal(ac authctx.AuthContext) bool {
	if ac.IsCustomerActor() {
		return true
	}
	return ac.Plane == authctx.PlaneMachine && ac.CredentialKind == authctx.CredentialTenantAPIKey && ac.ActorID != uuid.Nil()
}

func (s *Service) requireStorage() error {
	if s == nil || s.pool == nil || s.store == nil {
		return apperr.New(apperr.KindPrecondition, public.CodeStoreFailed, "conversation storage is not configured")
	}
	return nil
}

func (s *Service) validateManagedTarget(target store.ScheduleTarget) error {
	id, err := turncontrol.SessionID(target.Tenant, target.Owner, target.Conversation.String())
	if err != nil || id != target.Session || target.ExecutionID == "" || target.ExpectedRevertClock == nil || *target.ExpectedRevertClock < 0 {
		return apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "invalid schedule target")
	}
	return s.requireStorage()
}

func (s *Service) scheduleTarget(ctx context.Context, conversation uuid.UUID) (store.ScheduleTarget, error) {
	ac, err := s.customer(ctx)
	if err != nil {
		return store.ScheduleTarget{}, err
	}
	id, err := turncontrol.SessionID(ac.TenantID, ac.ActorID, conversation.String())
	if err != nil {
		return store.ScheduleTarget{}, err
	}
	return store.ScheduleTarget{
		Tenant: ac.TenantID, Owner: ac.ActorID, Conversation: conversation, Session: id,
	}, nil
}

func scheduleError(err error) error {
	switch {
	case errors.Is(err, store.ErrTurnConflict):
		return apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "schedule target changed")
	case errors.Is(err, store.ErrScheduleNotFound):
		return apperr.Wrap(err, apperr.KindNotFound, public.CodeSessionNotFound, "schedule or conversation not found")
	case errors.Is(err, store.ErrScheduleConflict):
		return apperr.Wrap(err, apperr.KindConflict, public.CodeInvalidInput, "request ID already used")
	case errors.Is(err, timing.ErrScheduleTrigger):
		return turncontrol.Invalid("trigger", apperr.ViolationInvalidFormat, "invalid schedule trigger")
	case errors.Is(err, domain.ErrScheduleChange):
		return turncontrol.Invalid("action", apperr.ViolationInvalidFormat, "invalid schedule change")
	default:
		if _, ok := errors.AsType[*apperr.Error](err); ok {
			return err
		}
		return apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "schedule storage failed")
	}
}
