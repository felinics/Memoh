package schedule

import (
	"context"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

type Entry struct {
	Item    domain.Schedule
	Preview string
}

type Page struct {
	Items                        []Entry
	NextPageToken, PrevPageToken string
}

// MySchedules lists only the current customer's persisted conversation schedules.
func (s *Service) MySchedules(ctx context.Context, size int32, token string) (Page, error) {
	var result Page
	ac, err := s.customer(ctx)
	if err != nil {
		return result, err
	}
	plan, err := pagination.PrepareList(s.cursorSealer, pagination.ListRequest{
		Procedure:      "/memoh.agentsession.v1.AgentScheduleService/ListSchedules",
		PrincipalScope: pagination.PrincipalTenant(ac.TenantID),
		FilterDigest:   pagination.NewFilterHasher().UUID("actor_id", &ac.ActorID).Hex(),
		SortField:      "trigger_at", SortDirection: pagination.SortAsc, CursorKind: pagination.CursorNullableTime,
		PageSize: size, PageToken: token,
	})
	if err != nil {
		return result, err
	}
	err = db.WithinTenantReadOpts(ctx, s.pool, ac.TenantID, &db.TxOptions{IsoLevel: db.IsoRepeatableRead}, func(ctx context.Context, r db.Reader) error {
		page, pageErr := s.store.OwnedSchedules(ctx, r, ac.TenantID, ac.ActorID, plan, s.cursorSealer)
		if pageErr != nil {
			return pageErr
		}
		result.NextPageToken, result.PrevPageToken = page.NextPageToken, page.PrevPageToken
		result.Items, pageErr = s.scheduleEntries(ctx, r, ac, page.Items)
		return pageErr
	})
	if err != nil {
		return Page{}, scheduleError(err)
	}
	return result, nil
}

func (s *Service) scheduleEntries(ctx context.Context, r db.Reader, ac authctx.AuthContext, rows []store.OwnedSchedule) ([]Entry, error) {
	ids := make([]uuid.UUID, len(rows))
	for i, row := range rows {
		id, err := turncontrol.SessionID(ac.TenantID, ac.ActorID, row.Item.ConversationID.String())
		if err != nil || id.UUID() != row.SessionID {
			return nil, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "invalid conversation mapping")
		}
		ids[i] = row.SessionID
	}
	previews, err := s.store.ConversationPreviews(ctx, r, ac.TenantID, ac.ActorID, ids)
	if err != nil {
		return nil, err
	}
	items := make([]Entry, len(rows))
	for i, row := range rows {
		items[i] = Entry{Item: row.Item, Preview: previews[row.SessionID]}
	}
	return items, nil
}

// ListSchedules returns a single conversation's active and paused timers.
func (s *Service) ListSchedules(ctx context.Context, conversation uuid.UUID, after *domain.ScheduleCursor, size int32) ([]domain.Schedule, error) {
	target, err := s.scheduleTarget(ctx, conversation)
	if err != nil {
		return nil, err
	}
	return s.list(ctx, target, after, size)
}

// ListManaged reads only the execution's original conversation and revision.
func (s *Service) ListManaged(ctx context.Context, target store.ScheduleTarget, after *domain.ScheduleCursor, size int32) ([]domain.Schedule, error) {
	if err := s.validateManagedTarget(target); err != nil {
		return nil, err
	}
	items, err := s.list(ctx, target, after, size)
	if err != nil {
		return nil, scheduleError(err)
	}
	return items, nil
}

func (s *Service) list(ctx context.Context, target store.ScheduleTarget, after *domain.ScheduleCursor, size int32) ([]domain.Schedule, error) {
	var items []domain.Schedule
	// A page can span the active and paused partitions. Read both at one snapshot.
	err := db.WithinTenantReadOpts(ctx, s.pool, target.Tenant, &db.TxOptions{IsoLevel: db.IsoRepeatableRead}, func(ctx context.Context, r db.Reader) error {
		var readErr error
		items, readErr = s.store.ListSchedules(ctx, r, target, after, size)
		return readErr
	})
	return items, err
}
