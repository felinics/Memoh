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

func TestResultCorrectionKeepsExecutionIdentity(t *testing.T) {
	t.Parallel()
	publisher := &eventstest.FakePublisher{}
	attempt := domain.Execution{TenantID: uuid.NewV7(), WorkspaceID: public.NewWorkspaceID(), ID: domain.NewExecutionID()}
	want := public.ProcessResultAvailableV1{TenantID: attempt.TenantID, WorkspaceID: attempt.WorkspaceID.UUID(), ExecutionID: attempt.ID.String()}
	lost := time.Now().UTC()
	for _, result := range []domain.ExecutionResult{
		{Result: domain.ResultLost, LostAt: lost},
		{Result: domain.ResultExit, ExitCode: new(int32(0)), FinishedAt: lost.Add(time.Minute)},
	} {
		attempt.Result = &result
		if err := shared.PublishResult(t.Context(), db.Tx{}, publisher, attempt); err != nil {
			t.Fatal(err)
		}
	}
	notices := publisher.Snapshot()
	if len(notices) != 2 || notices[0].ID == notices[1].ID || !notices[0].Time.Equal(lost) || !notices[1].Time.Equal(attempt.Result.FinishedAt) {
		t.Fatal("loss and confirmation need distinct notifications at their recorded times")
	}
	for _, notice := range notices {
		if notice.Scope != events.ScopeTenant || notice.TenantID != attempt.TenantID || notice.Subject != attempt.WorkspaceID.String() ||
			notice.Type != public.EventProcessResultAvailableV1 || notice.Data != want {
			t.Fatal("notification did not identify the original execution")
		}
	}
}

func TestResultNoticeRequiresAnIdentifiableOutcome(t *testing.T) {
	t.Parallel()
	publisher := &eventstest.FakePublisher{}
	tenant, workspace, id := uuid.NewV7(), public.NewWorkspaceID(), domain.NewExecutionID()
	result := &domain.ExecutionResult{Result: domain.ResultLost, LostAt: time.Now().UTC()}
	for _, incomplete := range []domain.Execution{
		{WorkspaceID: workspace, ID: id, Result: result},
		{TenantID: tenant, ID: id, Result: result},
		{TenantID: tenant, WorkspaceID: workspace, Result: result},
		{TenantID: tenant, WorkspaceID: workspace, ID: id},
	} {
		err := shared.PublishResult(t.Context(), db.Tx{}, publisher, incomplete)
		_ = apperrtest.RequireCode(t, err, public.CodeStoreFailed)
	}
	if publisher.Len() != 0 {
		t.Fatal("incomplete execution produced a result notification")
	}
}
