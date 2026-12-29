package store

import (
	"context"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

// OwnedSchedule is a directory entry checked against the current conversation owner.
type OwnedSchedule struct {
	SessionID uuid.UUID
	Item      domain.Schedule
}

// OwnedSchedules uses one snapshot across the timer page and content hydration.
// Page on metadata first so a retired resource cannot block subsequent pages.
func (s *Store) OwnedSchedules(ctx context.Context, r db.Reader, tenant, actor uuid.UUID, plan pagination.PreparedList, sealer *pagination.Sealer) (pagination.PageResult[OwnedSchedule], error) {
	var result pagination.PageResult[OwnedSchedule]
	page, err := pagination.FetchPage(ctx, sealer, plan, func(ctx context.Context, cur *pagination.Cursor) ([]jobs.TimerEntry, error) {
		return sessionTimers.Directory(ctx, r, tenant, actor, cur, plan.Limit)
	}, func(row jobs.TimerEntry) pagination.Cursor {
		return pagination.NullableTimeUUIDCursor(clockOverride(row.Time.TriggerAt), row.ID)
	})
	if err != nil {
		return result, err
	}
	result.NextPageToken, result.PrevPageToken = page.NextPageToken, page.PrevPageToken
	if len(page.Items) == 0 {
		return result, nil
	}
	ids := make([]uuid.UUID, len(page.Items))
	for i, item := range page.Items {
		ids[i] = item.ID
	}
	rows, err := s.q.ListOwnedScheduleContent(ctx, raw.UnwrapReader(r), sqlcgen.ListOwnedScheduleContentParams{TenantID: tenant, OwnerID: actor, Ids: ids})
	if err != nil {
		return result, err
	}
	content := make(map[uuid.UUID]sqlcgen.ListOwnedScheduleContentRow, len(rows))
	for _, row := range rows {
		content[row.ID] = row
	}
	for _, timer := range page.Items {
		row, ok := content[timer.ID]
		if !ok || row.ConversationID == nil || row.AgentSessionID != timer.ResourceID {
			continue
		}
		result.Items = append(result.Items, OwnedSchedule{SessionID: row.AgentSessionID, Item: domain.Schedule{
			ID: row.ID, ConversationID: *row.ConversationID, Time: timer.Time, CreatedAt: timer.CreatedAt,
			Description: row.Description, Message: row.Message,
		}})
	}
	return result, nil
}
