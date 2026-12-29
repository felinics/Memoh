package integration_test

import (
	"context"
	"strings"
	"testing"
	"uuid"

	v1 "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1/agentsessionv1connect"
	"github.com/felinics/memoh/v2/server/domains/agentsession"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turnview"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

func (f scheduleFixture) api(t *testing.T, actor uuid.UUID) agentsessionv1connect.AgentScheduleServiceClient {
	t.Helper()
	kr, err := crypto.NewKeyringFromSecret("v1", testSecretKeyV1, nil)
	if err != nil {
		t.Fatal(err)
	}
	sealer, err := pagination.NewSealer(kr)
	if err != nil {
		t.Fatal(err)
	}
	mod := agentsession.New(agentsession.Config{}, agentsession.Dependencies{Pool: f.pools.App, CursorSealer: sealer})
	t.Cleanup(func() { _ = mod.Close() })
	ac := authctxtest.Customer(actor, f.target.Tenant, public.PermChatUse)
	srv := rpckittest.NewEdgeServer(t, mod.RegisterPublic, rpckittest.WithStaticAuth(ac))
	return agentsessionv1connect.NewAgentScheduleServiceClient(srv.ConnectClient())
}

func TestScheduleSettingsRPC(t *testing.T) {
	f := newScheduleFixture(t)
	client := f.api(t, f.target.Owner)
	ctx := t.Context()
	req := &v1.ChangeScheduleRequest{
		RequestId: uuid.NewV7().String(), ConversationId: f.target.Conversation.String(),
		Action: &v1.ChangeScheduleRequest_Create{Create: &v1.ScheduleCreate{
			Description: "Morning", Message: "content",
			Trigger: &v1.ScheduleTrigger{Rule: &v1.ScheduleTrigger_Cron{Cron: "CRON_TZ=Asia/Shanghai 0 9 * * 1-5"}},
		}},
	}
	first, err := client.ChangeSchedule(ctx, req)
	if err != nil || first.GetSchedule().GetNextTriggerAt() == nil {
		t.Fatalf("create: %v %v", first, err)
	}
	id := first.GetSchedule().GetScheduleId()
	if replay, replayErr := client.ChangeSchedule(ctx, req); replayErr != nil || replay.GetSchedule().GetScheduleId() != id {
		t.Fatalf("lost response replay: %v %v", replay, replayErr)
	}
	req.RequestId = uuid.NewV7().String()
	req.Action = &v1.ChangeScheduleRequest_Update{Update: &v1.ScheduleUpdate{ScheduleId: id, Enabled: new(false)}}
	if _, err = client.ChangeSchedule(ctx, req); err != nil {
		t.Fatal(err)
	}
	page, err := client.ListSchedules(ctx, &v1.ListSchedulesRequest{})
	if err != nil || len(page.GetItems()) != 1 || page.GetItems()[0].GetNextTriggerAt() != nil ||
		page.GetItems()[0].GetConversationId() != req.GetConversationId() || page.GetItems()[0].GetTrigger().GetCron() != first.GetSchedule().GetTrigger().GetCron() {
		t.Fatalf("paused schedule: %v %v", page, err)
	}
	req.RequestId = uuid.NewV7().String()
	req.Action = &v1.ChangeScheduleRequest_DeleteScheduleId{DeleteScheduleId: id}
	if _, err = f.api(t, uuid.NewV7()).ChangeSchedule(ctx, req); err == nil {
		t.Fatal("another actor deleted the schedule")
	}
	if _, err = client.ChangeSchedule(ctx, req); err != nil {
		t.Fatal(err)
	}
	if page, err = client.ListSchedules(ctx, &v1.ListSchedulesRequest{}); err != nil || len(page.GetItems()) != 0 {
		t.Fatalf("after deletion: %v %v", page, err)
	}
}

func TestScheduleSettingsPageScope(t *testing.T) {
	f := newScheduleFixture(t)
	client := f.api(t, f.target.Owner)
	for range 3 {
		f.change(t, uuid.NewV7(), newReminder())
	}
	req := &v1.ListSchedulesRequest{PageSize: 1}
	first, err := client.ListSchedules(t.Context(), req)
	if err != nil || len(first.GetItems()) != 1 || first.GetNextPageToken() == "" {
		t.Fatalf("first: %v %v", first, err)
	}
	req.PageToken = first.GetNextPageToken()
	other := f.api(t, uuid.NewV7())
	if _, err = other.ListSchedules(t.Context(), req); err == nil {
		t.Fatal("foreign actor reused a page token")
	}
	if page, listErr := other.ListSchedules(t.Context(), &v1.ListSchedulesRequest{}); listErr != nil || len(page.GetItems()) != 0 {
		t.Fatalf("foreign actor listing: %v %v", page, listErr)
	}
	second, err := client.ListSchedules(t.Context(), req)
	if err != nil || len(second.GetItems()) != 1 || second.GetPrevPageToken() == "" || first.GetItems()[0].GetScheduleId() == second.GetItems()[0].GetScheduleId() {
		t.Fatalf("second: %v %v", second, err)
	}
	req.PageToken = second.GetPrevPageToken()
	back, err := client.ListSchedules(t.Context(), req)
	if err != nil || len(back.GetItems()) != 1 || first.GetItems()[0].GetScheduleId() != back.GetItems()[0].GetScheduleId() {
		t.Fatalf("previous: %v %v", back, err)
	}
}

func TestScheduleSettingsCrossConversationOrder(t *testing.T) {
	f := newScheduleFixture(t)
	client := f.api(t, f.target.Owner)
	other := uuid.NewV7()
	id, err := turncontrol.SessionID(f.target.Tenant, f.target.Owner, other.String())
	if err != nil {
		t.Fatal(err)
	}
	err = f.pools.App.WithinTenantTx(f.ctx, f.target.Tenant, nil, func(ctx context.Context, tx db.Tx) error {
		_, createErr := f.st.CreateSession(ctx, tx, store.CreateSessionParams{
			ID: id, TenantID: f.target.Tenant, ActorID: &f.target.Owner, ConversationID: &other,
		})
		return createErr
	})
	if err != nil {
		t.Fatal(err)
	}
	paused := f.change(t, uuid.NewV7(), newReminder())
	f.change(t, uuid.NewV7(), domain.ScheduleChange{Action: domain.ScheduleUpdate, ID: paused.ID, Enabled: new(false)})
	later := f.change(t, uuid.NewV7(), newReminder())
	early := newReminder()
	early.Trigger.DelaySeconds = new(int64(60))
	first, err := f.op.ChangeSchedule(f.ctx, other, uuid.NewV7(), early)
	if err != nil {
		t.Fatal(err)
	}
	req := &v1.ListSchedulesRequest{PageSize: 2}
	page, err := client.ListSchedules(t.Context(), req)
	if err != nil || len(page.GetItems()) != 2 || page.GetItems()[0].GetScheduleId() != first.ID.String() ||
		page.GetItems()[0].GetConversationId() != other.String() || page.GetItems()[1].GetScheduleId() != later.ID.String() {
		t.Fatalf("global order: %v %v", page, err)
	}
	req.PageToken = page.GetNextPageToken()
	page, err = client.ListSchedules(t.Context(), req)
	if err != nil || len(page.GetItems()) != 1 || page.GetItems()[0].GetScheduleId() != paused.ID.String() || page.GetNextPageToken() != "" {
		t.Fatalf("paused page: %v %v", page, err)
	}
	req.PageToken = page.GetPrevPageToken()
	back, err := client.ListSchedules(t.Context(), req)
	if err != nil || len(back.GetItems()) != 2 || back.GetItems()[0].GetScheduleId() != first.ID.String() {
		t.Fatalf("cross-partition back: %v %v", back, err)
	}
}

func TestScheduleSettingsInputLimits(t *testing.T) {
	f := newScheduleFixture(t)
	client := f.api(t, f.target.Owner)
	for _, field := range []string{"message", "description"} {
		c := &v1.ScheduleCreate{Message: "report", Description: "title", Trigger: &v1.ScheduleTrigger{Rule: &v1.ScheduleTrigger_DelaySeconds{DelaySeconds: 60}}}
		if field == "message" {
			c.Message = strings.Repeat("x", 16001)
		} else {
			c.Description = strings.Repeat("x", 161)
		}
		_, err := client.ChangeSchedule(t.Context(), &v1.ChangeScheduleRequest{
			RequestId: uuid.NewV7().String(), ConversationId: f.target.Conversation.String(), Action: &v1.ChangeScheduleRequest_Create{Create: c},
		})
		if err == nil {
			t.Fatalf("accepted oversized %s", field)
		}
	}
}

func TestScheduleHistoryProjectsScheduleEvent(t *testing.T) {
	record := domain.CommitRecord{
		SourceEventID: "schedule:id:fire:1",
		Payload:       domain.SchedulePayload{ScheduleID: "id", Description: "Daily digest", Message: "Report"},
	}
	if _, isUser := turnview.AnchorContent(record).(op.UserMessage); isUser {
		t.Fatalf("schedule event must not project as UserMessage")
	}
	item, ok := turnview.AnchorContent(record).(op.ScheduleEvent)
	if !ok || item.ScheduleID != "id" || item.Description != "Daily digest" || item.Message != "Report" {
		t.Fatalf("unexpected history projection: %+v", item)
	}
}
