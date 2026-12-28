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
	var result domain.Schedule
	err = s.pool.WithinTenantTx(ctx, target.Tenant, nil, func(ctx context.Context, tx db.Tx) error {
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
	if err := authctx.AuthorizeTenant(ctx, false, public.PermChatUse); err != nil {
		return authctx.AuthContext{}, err
	}
	ac, _ := authctx.FromContext(ctx)
	if !ac.IsCustomerActor() || ac.Plane != authctx.PlaneCustomer {
		return authctx.AuthContext{}, apperr.New(apperr.KindPermissionDenied, authctx.CodeCustomerOnly, "customer session required")
	}
	if s == nil || s.pool == nil || s.store == nil {
		return authctx.AuthContext{}, apperr.New(apperr.KindPrecondition, public.CodeStoreFailed, "conversation storage is not configured")
	}
	return ac, nil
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
