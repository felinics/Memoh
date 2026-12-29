package shared_test

import (
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/events/eventstest"
)

func TestPublishResultEventPreservesNotificationIdentity(t *testing.T) {
	t.Parallel()
	publisher := &eventstest.FakePublisher{}
	eventID, tenant := uuid.NewV7(), uuid.NewV7()
	workspace, execution := public.NewWorkspaceID(), domain.NewExecutionID()
	recordedAt := time.UnixMilli(123456789).UTC()
	if err := shared.PublishResultEvent(t.Context(), db.Tx{}, publisher, eventID, tenant, workspace, execution, recordedAt); err != nil {
		t.Fatal(err)
	}
	notices := publisher.Snapshot()
	if len(notices) != 1 {
		t.Fatalf("published %d result notifications, want 1", len(notices))
	}
	notice := notices[0]
	if notice.ID != eventID || !notice.Time.Equal(recordedAt) {
		t.Fatal("notification did not preserve the original event ID and recording time")
	}
	want := public.ProcessResultAvailableV1{TenantID: tenant, WorkspaceID: workspace.UUID(), ExecutionID: execution.String()}
	if notice.Scope != events.ScopeTenant || notice.TenantID != tenant || notice.Subject != workspace.String() ||
		notice.Source != public.EventSource || notice.Type != public.EventProcessResultAvailableV1 || notice.Data != want {
		t.Fatal("notification did not identify the original execution")
	}
}

func TestPublishResultEventRejectsMissingIdentityOrPublisher(t *testing.T) {
	t.Parallel()
	publisher := &eventstest.FakePublisher{}
	eventID, tenant := uuid.NewV7(), uuid.NewV7()
	workspace, execution := public.NewWorkspaceID(), domain.NewExecutionID()
	for name, tc := range map[string]struct {
		publisher events.Publisher
		eventID   uuid.UUID
		tenant    uuid.UUID
		workspace public.WorkspaceID
		execution domain.ExecutionID
	}{
		"publisher": {nil, eventID, tenant, workspace, execution},
		"event":     {publisher, uuid.Nil(), tenant, workspace, execution},
		"tenant":    {publisher, eventID, uuid.Nil(), workspace, execution},
		"workspace": {publisher, eventID, tenant, public.WorkspaceID{}, execution},
		"execution": {publisher, eventID, tenant, workspace, domain.ExecutionID{}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			err := shared.PublishResultEvent(t.Context(), db.Tx{}, tc.publisher, tc.eventID, tc.tenant, tc.workspace, tc.execution, time.Now().UTC())
			_ = apperrtest.RequireCode(t, err, public.CodeStoreFailed)
			if publisher.Len() != 0 {
				t.Fatal("incomplete execution produced a result notification")
			}
		})
	}
}
