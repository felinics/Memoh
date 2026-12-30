package integration_test

import (
	"context"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
)

func TestSubagentScheduleConstraintsAndLegacyPause(t *testing.T) {
	f := newScheduleFixture(t)
	childConv := uuid.NewV7()
	childID, err := turncontrol.SessionID(f.target.Tenant, f.target.Owner, childConv.String())
	if err != nil {
		t.Fatal(err)
	}
	err = f.pools.App.WithinTenantTx(f.ctx, f.target.Tenant, nil, func(txCtx context.Context, tx db.Tx) error {
		_, createErr := f.st.CreateSubagentSession(txCtx, tx, store.CreateSubagentSessionParams{
			TenantID:          f.target.Tenant,
			ActorID:           f.target.Owner,
			ParentSessionID:   f.target.Session,
			RootSessionID:     f.target.Session,
			ChildSessionID:    childID,
			ChildConversation: childConv,
			ChildName:         "child",
			Prompt:            "work",
			Settings: domain.LlmSettingsSnapshotPayload{
				ProviderID: llm.NewProviderID(),
				Protocol:   llm.ProtocolResponses,
				Model:      "gpt-test",
			},
			SourceEventID: "subagent_settings:" + uuid.NewV7().String(),
		})
		return createErr
	})
	if err != nil {
		t.Fatalf("CreateSubagentSession: %v", err)
	}

	// 1. Creating a schedule on a subagent returns precondition, not not-found.
	_, err = f.op.ChangeSchedule(f.ctx, childConv, uuid.NewV7(), newReminder())
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeInvalidInput)

	// 2. Seed a legacy schedule directly on the subagent session to test update/delete/fire compatibility.
	legacyReq := uuid.NewV7()
	rootTarget := f.target
	childTarget := store.ScheduleTarget{
		Tenant:       f.target.Tenant,
		Owner:        f.target.Owner,
		Conversation: childConv,
		Session:      childID,
	}
	var legacyID uuid.UUID
	timers := jobs.ScheduleService{Topic: store.ScheduleTopic}
	err = f.pools.App.WithinTenantTx(f.ctx, f.target.Tenant, nil, func(txCtx context.Context, tx db.Tx) error {
		timer, schedErr := timers.ScheduleTx(txCtx, tx, jobs.ScheduleScope{
			TenantID:    childTarget.Tenant,
			ResourceID:  childTarget.Session.UUID(),
			DirectoryID: childTarget.Owner,
		}, *newReminder().Trigger, nil)
		if schedErr != nil {
			return schedErr
		}
		legacyID = timer.ID
		return nil
	})
	if err != nil {
		t.Fatalf("seed legacy subagent timer: %v", err)
	}
	if _, err = f.admin.Exec(f.ctx, `INSERT INTO public.agent_session_schedules (id, tenant_id, agent_session_id, description, message) VALUES ($1, $2, $3, $4, $5)`,
		legacyID, childTarget.Tenant, childTarget.Session.UUID(), "legacy", "legacy msg"); err != nil {
		t.Fatalf("seed legacy subagent schedule: %v", err)
	}

	// Update / enable on subagent is rejected.
	_, err = f.op.ChangeSchedule(f.ctx, childConv, uuid.NewV7(), domain.ScheduleChange{
		Action:  domain.ScheduleUpdate,
		ID:      legacyID,
		Enabled: new(true),
	})
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeInvalidInput)

	// Firing a legacy due schedule on a subagent pauses the timer without creating a delivery or deleting the schedule row.
	f.target = childTarget
	keys := f.due(t)
	if len(keys) != 1 || keys[0].ID != legacyID {
		t.Fatalf("expected legacy due key, got %+v", keys)
	}
	fired, err := f.fire(keys[0])
	if err != nil || fired {
		t.Fatalf("legacy subagent schedule fired=%t err=%v, want false/nil", fired, err)
	}
	if pending := f.pending(t); len(pending) != 0 {
		t.Fatalf("expected no pending delivery for paused legacy subagent schedule, got %+v", pending)
	}
	var nextTrigger *time.Time
	if err = f.admin.QueryRow(f.ctx, `SELECT trigger_at FROM public.sys_dynamic_schedules WHERE tenant_id = $1 AND topic = $2 AND scope_id = $3 AND id = $4`,
		childTarget.Tenant, store.ScheduleTopic, childTarget.Session.UUID(), legacyID).Scan(&nextTrigger); err != nil {
		t.Fatalf("query paused timer: %v", err)
	}
	if nextTrigger != nil {
		t.Fatalf("expected legacy timer paused (trigger_at NULL), got %v", nextTrigger)
	}

	// Authorized owner can still delete the legacy subagent schedule cleanly.
	deleted, err := f.op.ChangeSchedule(f.ctx, childConv, legacyReq, domain.ScheduleChange{
		Action: domain.ScheduleDelete,
		ID:     legacyID,
	})
	if err != nil || deleted.ID != legacyID {
		t.Fatalf("delete legacy subagent schedule: item=%+v err=%v", deleted, err)
	}
	// Exact receipt replay succeeds even on a subagent after deletion.
	replayed, err := f.op.ChangeSchedule(f.ctx, childConv, legacyReq, domain.ScheduleChange{
		Action: domain.ScheduleDelete,
		ID:     legacyID,
	})
	if err != nil || replayed.ID != legacyID {
		t.Fatalf("replay delete receipt: item=%+v err=%v", replayed, err)
	}
	f.target = rootTarget
}
