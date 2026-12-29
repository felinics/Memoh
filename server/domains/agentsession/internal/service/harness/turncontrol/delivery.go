package turncontrol

import (
	"context"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

var _ SystemDelivery = (*SystemDeliverer)(nil)

// SystemDelivery admits internal system controls (EventReady / AwaitTimeout) into a
// session's Redis control queue and dispatches the corresponding River wakeup.
// During a turn's closing=1 window or active cancellation, delivery returns
// store.ErrTurnConflict so upstream callers retain retry responsibility.
type SystemDelivery interface {
	DeliverEventReady(ctx context.Context, key store.TurnKey, ctrl EventReadyControl) error
	DeliverAwaitTimeout(ctx context.Context, key store.TurnKey, ctrl AwaitTimeoutControl) error
	DeliverScheduleDelivery(ctx context.Context, key store.TurnKey, ctrl ScheduleDeliveryControl) error
	DeliverExecutionUpdated(ctx context.Context, key store.TurnKey, ctrl ExecutionUpdatedControl) error
	DeliverSubagentNotification(ctx context.Context, key store.TurnKey, ctrl SubagentNotificationControl) error
	DeliverSystemControl(ctx context.Context, key store.TurnKey, ctrl SystemControl) error
}

// SystemControlStore is the narrow Redis turn-store contract required for system control admission.
type SystemControlStore interface {
	AdmitSystemControl(ctx context.Context, key store.TurnKey, control store.TurnControl) (bool, error)
}

// SystemDeliverer delivers validated system controls to Redis and dispatches River wakeups.
type SystemDeliverer struct {
	turns   SystemControlStore
	enqueue domain.WakeupHandler
}

// NewSystemDeliverer binds a Redis turn store and wakeup handler into a SystemDelivery implementation.
func NewSystemDeliverer(turns SystemControlStore, enqueue domain.WakeupHandler) *SystemDeliverer {
	return &SystemDeliverer{turns: turns, enqueue: enqueue}
}

// DeliverEventReady admits an EventReady control and dispatches a WakeupReasonEventReady signal.
func (d *SystemDeliverer) DeliverEventReady(ctx context.Context, key store.TurnKey, ctrl EventReadyControl) error {
	sc, err := NewEventReadyControl(ctrl.InstanceID, ctrl.EventID, ctrl.CompletionSourceID)
	if err != nil {
		return err
	}
	return d.DeliverSystemControl(ctx, key, sc)
}

// DeliverAwaitTimeout admits an AwaitTimeout control and dispatches a WakeupReasonAwaitTimeout signal.
func (d *SystemDeliverer) DeliverAwaitTimeout(ctx context.Context, key store.TurnKey, ctrl AwaitTimeoutControl) error {
	var (
		sc  SystemControl
		err error
	)
	if ctrl.Dynamic {
		sc, err = NewDynamicAwaitTimeoutControl(ctrl.InstanceID)
	} else {
		sc, err = NewAwaitTimeoutControl(ctrl.InstanceID)
	}
	if err != nil {
		return err
	}
	return d.DeliverSystemControl(ctx, key, sc)
}

// DeliverScheduleDelivery admits a fired schedule occurrence and dispatches a steer wakeup.
func (d *SystemDeliverer) DeliverScheduleDelivery(ctx context.Context, key store.TurnKey, ctrl ScheduleDeliveryControl) error {
	sc, err := NewScheduleDeliveryControl(ctrl.ScheduleID, ctrl.FireSeq)
	if err != nil {
		return err
	}
	return d.DeliverSystemControl(ctx, key, sc)
}

// DeliverExecutionUpdated admits a background execution completion control and dispatches a wakeup.
func (d *SystemDeliverer) DeliverExecutionUpdated(ctx context.Context, key store.TurnKey, ctrl ExecutionUpdatedControl) error {
	sc, err := NewExecutionUpdatedControl(ctrl)
	if err != nil {
		return err
	}
	return d.DeliverSystemControl(ctx, key, sc)
}

// DeliverSubagentNotification admits a durable child-to-parent notification control and dispatches a wakeup.
func (d *SystemDeliverer) DeliverSubagentNotification(ctx context.Context, key store.TurnKey, ctrl SubagentNotificationControl) error {
	sc, err := NewSubagentNotificationControl(ctrl.SourceEventID, ctrl.Kind)
	if err != nil {
		return err
	}
	return d.DeliverSystemControl(ctx, key, sc)
}

// DeliverSystemControl validates and enqueues ctrl in Redis, propagating store.ErrTurnConflict
// during closing=1 or active cancellation so callers retry instead of dropping delivery.
func (d *SystemDeliverer) DeliverSystemControl(ctx context.Context, key store.TurnKey, ctrl SystemControl) error {
	if d == nil || d.turns == nil || d.enqueue == nil {
		return apperr.New(apperr.KindPrecondition, public.CodeStoreFailed, "system control delivery is not configured")
	}
	tc, reason, err := EncodeSystemControl(ctrl)
	if err != nil {
		return err
	}
	wake, err := d.turns.AdmitSystemControl(ctx, key, tc)
	if err != nil {
		return err
	}
	if !wake {
		return nil
	}
	// Durable producers can retry this admission. Do not detach the dispatch
	// from a draining maintenance pass as we do for accepted user input.
	dispatch, cancel := context.WithTimeout(ctx, wakeTimeout)
	defer cancel()
	return d.enqueue(dispatch, domain.WakeupRequest{TenantID: key.TenantID, SessionID: key.SessionID, Reason: reason})
}
