package sessionoperator

import (
	"context"
	"encoding/json/v2"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/schedule"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
	timing "github.com/felinics/memoh/v2/server/kernel/schedule"
)

const managedSchedulePageSize = 32

type managedScheduleItem struct {
	ScheduleID    string    `json:"schedule_id"`
	Description   string    `json:"description,omitzero"`
	Message       string    `json:"message,omitzero"`
	At            time.Time `json:"at,omitzero"`
	Cron          string    `json:"cron,omitzero"`
	Enabled       bool      `json:"enabled"`
	NextTriggerAt time.Time `json:"next_trigger_at,omitzero"`
	CreatedAt     time.Time `json:"created_at,omitzero"`
}

type managedSchedulePage struct {
	Items     []managedScheduleItem `json:"items"`
	NextAfter string                `json:"next_after,omitzero"`
}

func (s *Operator) managedSchedule(ctx context.Context, caller op.ManagedAskCaller, view managedAskView, req op.ManagedRequest) ([]byte, error) {
	target := store.ScheduleTarget{
		Tenant: caller.TenantID, Owner: caller.ActorID, Conversation: view.conversation, Session: view.session.ID,
		ExecutionID: caller.ExecutionID, ExpectedRevertClock: &view.session.RevertClock, ExpectedTurnClock: req.Clock,
	}
	svc := schedule.New(s.pool, s.store, s.cursorSealer)
	if req.Path == managedScheduleList {
		return s.listManagedSchedules(ctx, svc, target, req.PageToken)
	}
	request, err := scheduleCommandID("message_id", req.MessageID)
	if err != nil {
		return nil, err
	}
	change, err := managedScheduleChange(req)
	if err != nil {
		return nil, err
	}
	item, err := svc.ChangeManaged(ctx, target, request, change)
	if err != nil {
		return nil, managedWriteError(err)
	}
	if change.Action == domain.ScheduleDelete {
		return json.Marshal(struct {
			ScheduleID string `json:"schedule_id"`
			Deleted    bool   `json:"deleted"`
		}{item.ID.String(), true})
	}
	return json.Marshal(scheduleStatus(item))
}

func scheduleCommandID(field, raw string) (uuid.UUID, error) {
	id, err := uuid.Parse(raw)
	if err != nil || id == uuid.Nil() || id.String() != raw {
		return uuid.Nil(), turncontrol.Invalid(field, apperr.ViolationInvalidFormat, "expected a canonical nonzero UUID")
	}
	return id, nil
}

func managedScheduleChange(req op.ManagedRequest) (domain.ScheduleChange, error) {
	change := domain.ScheduleChange{Enabled: req.Enabled}
	switch req.Path {
	case managedScheduleCreate:
		change.Action = domain.ScheduleCreate
		if req.ScheduleID != "" {
			return domain.ScheduleChange{}, turncontrol.Invalid("schedule_id", apperr.ViolationNotAllowed, "schedule ID is assigned on creation")
		}
	case managedScheduleUpdate, managedScheduleDelete:
		id, err := scheduleCommandID("schedule_id", req.ScheduleID)
		if err != nil {
			return domain.ScheduleChange{}, err
		}
		change.ID, change.Action = id, domain.ScheduleUpdate
		if req.Path == managedScheduleDelete {
			change.Action = domain.ScheduleDelete
		}
	default:
		return domain.ScheduleChange{}, managedAskDenied()
	}
	if req.Description != "" {
		change.Description = &req.Description
	}
	if req.Message != "" {
		change.Message = &req.Message
	}
	if req.At != "" || req.Cron != "" || req.DelaySeconds != nil {
		change.Trigger = &timing.Trigger{At: req.At, Cron: req.Cron, DelaySeconds: req.DelaySeconds}
	}
	return change, nil
}

func scheduleStatus(item domain.Schedule) managedScheduleItem {
	return managedScheduleItem{
		ScheduleID:    item.ID.String(),
		Description:   item.Description,
		Message:       item.Message,
		At:            item.Time.At.UTC(),
		Cron:          item.Time.Cron,
		Enabled:       !item.Paused(),
		NextTriggerAt: item.Time.TriggerAt.UTC(),
		CreatedAt:     item.CreatedAt.UTC(),
	}
}

func managedSchedulePlan(sealer *pagination.Sealer, target store.ScheduleTarget, token string) (pagination.PreparedList, error) {
	return pagination.PrepareList(sealer, pagination.ListRequest{
		Procedure:      "managed/schedule/list",
		PrincipalScope: pagination.PrincipalTenant(target.Tenant),
		FilterDigest: pagination.NewFilterHasher().UUID("owner", &target.Owner).UUID("conversation", &target.Conversation).
			Int64("revert_clock", *target.ExpectedRevertClock).Hex(),
		SortField: "trigger_at", SortDirection: pagination.SortAsc, CursorKind: pagination.CursorNullableTime,
		PageSize: managedSchedulePageSize, PageToken: token,
	})
}

func (s *Operator) listManagedSchedules(ctx context.Context, svc *schedule.Service, target store.ScheduleTarget, token string) ([]byte, error) {
	plan, err := managedSchedulePlan(s.cursorSealer, target, token)
	if err != nil {
		return nil, err
	}
	if plan.Cursor.IsBackward() {
		return nil, pagination.InvalidPageTokenError()
	}
	var after *domain.ScheduleCursor
	if cur := plan.Cursor; cur != nil {
		after = &domain.ScheduleCursor{ID: *cur.UUID}
		if cur.Time != nil {
			after.TriggerAt = *cur.Time
		}
	}
	rows, err := svc.ListManaged(ctx, target, after, plan.Limit)
	if err != nil {
		return nil, err
	}
	page, err := pagination.FinalizePage(s.cursorSealer, plan.Scope, plan.Cursor, rows, plan.PageSize, func(item domain.Schedule) pagination.Cursor {
		if item.Paused() {
			return pagination.NullableTimeUUIDCursor(nil, item.ID)
		}
		return pagination.TimeUUIDCursor(item.Time.TriggerAt, item.ID)
	})
	if err != nil {
		return nil, err
	}
	result := managedSchedulePage{Items: make([]managedScheduleItem, len(page.Items)), NextAfter: page.NextPageToken}
	for i, item := range page.Items {
		result.Items[i] = scheduleStatus(item)
	}
	return json.Marshal(result)
}
