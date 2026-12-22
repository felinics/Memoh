package service_test

import (
	"encoding/json/v2"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/_template/internal/service"
	"github.com/felinics/memoh/v2/server/domains/_template/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/flags"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

func TestSyncItemJobArgsContract(t *testing.T) {
	t.Parallel()

	in := service.SyncItemJobArgs{
		TenantID: uuid.NewV7(),
		ItemID:   uuid.NewV7(),
	}
	if in.Kind() != service.SyncItemJobKind {
		t.Fatalf("Kind() = %q, want %q", in.Kind(), service.SyncItemJobKind)
	}
	policy := in.InsertPolicy()
	if policy.Queue != service.QueueName || policy.MaxAttempts != service.SyncItemMaxAttempts {
		t.Fatalf("InsertPolicy() = %+v, want queue=%q maxAttempts=%d", policy, service.QueueName, service.SyncItemMaxAttempts)
	}
	if gotTenant, gotUser := in.LogScope(); gotTenant != in.TenantID.String() || gotUser != "" {
		t.Fatalf("LogScope() = (%q, %q), want (%q, \"\")", gotTenant, gotUser, in.TenantID.String())
	}
	if gotTenant, gotUser := (service.SyncItemJobArgs{}).LogScope(); gotTenant != "" || gotUser != "" {
		t.Fatalf("zero LogScope() = (%q, %q), want (\"\", \"\")", gotTenant, gotUser)
	}

	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal SyncItemJobArgs: %v", err)
	}
	var decoded service.SyncItemJobArgs
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal SyncItemJobArgs: %v", err)
	}
	if decoded != in {
		t.Fatalf("round-trip mismatch: got %+v, want %+v", decoded, in)
	}
}

func TestServicePreDatabaseGuards(t *testing.T) {
	t.Parallel()

	tenantID := uuid.NewV7()
	actorID := uuid.NewV7()

	blockedFlags := flags.NewStore(nil, []flags.ReleaseRule{
		{Key: service.FlagEnableTemplateWrites, Scope: flags.ScopeTenant, Enabled: false},
	})
	svcBlocked := service.New(service.Options{}, service.Dependencies{Flags: blockedFlags})

	_, err := svcBlocked.CreateItem(t.Context(), public.CreateItemInput{
		TenantID: tenantID,
		ActorID:  actorID,
		Name:     "Starter Item",
	})
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeFeatureBlocked)

	svcOffline := service.New(service.Options{}, service.Dependencies{})

	_, err = svcOffline.CreateItem(t.Context(), public.CreateItemInput{
		TenantID: tenantID,
		ActorID:  actorID,
		Name:     "   ",
	})
	_ = apperrtest.RequireCode(t, err, public.CodeInvalidInput)
	_ = apperrtest.RequireViolation(t, err, "name", apperr.ViolationRequired)

	_, err = svcOffline.CreateItem(t.Context(), public.CreateItemInput{
		TenantID: tenantID,
		ActorID:  actorID,
		Name:     "Starter Item",
	})
	_ = apperrtest.RequireError(t, err, apperr.KindInternal, public.CodeStoreFailed)

	_, err = svcOffline.ListItems(t.Context(), uuid.Nil(), pagination.DefaultPageSize)
	_ = apperrtest.RequireCode(t, err, public.CodeInvalidInput)
	_ = apperrtest.RequireViolation(t, err, "tenant_id", apperr.ViolationRequired)

	_, err = svcOffline.ListItems(t.Context(), tenantID, -1)
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, pagination.CodeInvalidPageSize)
	_ = apperrtest.RequireViolationWithParam(t, err, "page_size", apperr.ViolationMinValue, "min", "0")

	items, err := svcOffline.ListItems(t.Context(), tenantID, pagination.DefaultPageSize)
	if err != nil {
		t.Fatalf("offline ListItems failed: %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("offline ListItems returned %d items, want 0", len(items))
	}

	if syncErr := svcOffline.SyncItem(t.Context(), uuid.Nil(), uuid.Nil()); syncErr != nil {
		t.Fatalf("SyncItem with zero IDs failed: %v", syncErr)
	}

	err = svcOffline.HandleItemCreatedTx(t.Context(), db.Tx{}, events.StoredEvent{
		ID:      uuid.NewV7(),
		Type:    public.EventItemCreatedV1,
		Payload: []byte("{invalid"),
	})
	_ = apperrtest.RequireCode(t, err, public.CodeInvalidInput)
	_ = apperrtest.RequireViolation(t, err, "payload", apperr.ViolationInvalidSyntax)

	err = svcOffline.HandleItemCreatedTx(t.Context(), db.Tx{}, events.StoredEvent{
		ID:   uuid.NewV7(),
		Type: public.EventItemCreatedV1,
	})
	_ = apperrtest.RequireCode(t, err, public.CodeInvalidInput)
	_ = apperrtest.RequireViolation(t, err, "tenant_id", apperr.ViolationRequired)
}
