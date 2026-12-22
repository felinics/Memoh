package service_test

import (
	"testing"
	"time"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/notiftest"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/service"
	"github.com/felinics/memoh/v2/server/domains/notifications/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
	kernelevents "github.com/felinics/memoh/v2/server/kernel/events"
)

func TestServicePreDBValidationAndFailClosedGuards(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	userID := uuid.NewV7()
	otherUserID := uuid.NewV7()
	tenantID := uuid.NewV7()

	t.Run("missing identifiers rejected before persistence", func(t *testing.T) {
		t.Parallel()
		svc := service.New(service.Options{}, service.Dependencies{})

		_, err := svc.CreateTemplatedInboxItem(ctx, public.CreateTemplatedInboxItemInput{})
		_ = apperrtest.RequireViolation(t, err, "recipient_user_id", apperr.ViolationRequired)

		_, err = svc.GetUnreadCount(ctx, uuid.Nil(), nil)
		_ = apperrtest.RequireViolation(t, err, "user_id", apperr.ViolationRequired)

		_, err = svc.ListInboxItems(ctx, public.ListInboxItemsParams{})
		_ = apperrtest.RequireViolation(t, err, "recipient_user_id", apperr.ViolationRequired)

		_, err = svc.MarkInboxItemRead(ctx, uuid.Nil(), public.InboxItemID{})
		_ = apperrtest.RequireViolation(t, err, "user_id", apperr.ViolationRequired)
		_ = apperrtest.RequireViolation(t, err, "item_id", apperr.ViolationRequired)

		_, err = svc.MarkAllInboxRead(ctx, uuid.Nil(), nil)
		_ = apperrtest.RequireViolation(t, err, "user_id", apperr.ViolationRequired)

		err = svc.DeleteInboxItem(ctx, userID, public.InboxItemID{})
		_ = apperrtest.RequireViolation(t, err, "item_id", apperr.ViolationRequired)

		_, err = svc.GetPreferences(ctx, uuid.Nil(), nil)
		_ = apperrtest.RequireViolation(t, err, "user_id", apperr.ViolationRequired)

		_, err = svc.UpdatePreferences(ctx, uuid.Nil(), nil, nil)
		_ = apperrtest.RequireViolation(t, err, "user_id", apperr.ViolationRequired)

		_, err = svc.ResetPreferences(ctx, uuid.Nil(), nil, nil)
		_ = apperrtest.RequireViolation(t, err, "user_id", apperr.ViolationRequired)

		_, err = svc.IsChannelEnabled(ctx, uuid.Nil(), nil, public.CategoryAccount, public.ChannelInApp)
		_ = apperrtest.RequireViolation(t, err, "user_id", apperr.ViolationRequired)

		err = svc.SetChannelEnabled(ctx, uuid.Nil(), nil, public.CategoryAccount, public.ChannelInApp, false)
		_ = apperrtest.RequireViolation(t, err, "user_id", apperr.ViolationRequired)

		// Required categories stay immutable without hitting the database.
		enabled, reqErr := svc.IsChannelEnabled(ctx, userID, nil, public.CategorySecurity, public.ChannelInApp)
		if reqErr != nil || !enabled {
			t.Fatalf("IsChannelEnabled(SECURITY) = (%v, %v), want (true, nil)", enabled, reqErr)
		}
		err = svc.SetChannelEnabled(ctx, userID, nil, public.CategorySecurity, public.ChannelInApp, false)
		_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeMandatoryCategory)
	})

	t.Run("nil tenant reader fails closed on tenant-scoped preference requests", func(t *testing.T) {
		t.Parallel()
		svc := service.New(service.Options{}, service.Dependencies{})

		_, getErr := svc.GetPreferences(ctx, userID, &tenantID)
		_ = apperrtest.RequireError(t, getErr, apperr.KindInternal, public.CodePreconditionFailed)

		_, updErr := svc.UpdatePreferences(ctx, userID, &tenantID, []public.ChannelPreferencePatch{{
			Category: public.CategoryAccount,
			Channel:  public.ChannelInApp,
			Enabled:  new(false),
		}})
		_ = apperrtest.RequireError(t, updErr, apperr.KindInternal, public.CodePreconditionFailed)

		_, resetErr := svc.ResetPreferences(ctx, userID, &tenantID, nil)
		_ = apperrtest.RequireError(t, resetErr, apperr.KindInternal, public.CodePreconditionFailed)
	})

	t.Run("non-member deleted unknown tenant and IAM failures fail closed", func(t *testing.T) {
		t.Parallel()
		deletedTenantID := uuid.NewV7()
		tenants := notiftest.NewFakeTenantReader(
			iampub.TenantSummary{
				Tenant:       iampub.Tenant{ID: iampub.TenantIDFromUUID(tenantID), Status: iampub.TenantActive},
				PrimaryOwner: iampub.UserIDFromUUID(otherUserID),
			},
			iampub.TenantSummary{
				Tenant:       iampub.Tenant{ID: iampub.TenantIDFromUUID(deletedTenantID), Status: iampub.TenantDeleted},
				PrimaryOwner: iampub.UserIDFromUUID(userID),
			},
		)
		tenants.SetMember(iampub.TenantIDFromUUID(deletedTenantID), iampub.UserIDFromUUID(userID), true)
		svc := service.New(service.Options{}, service.Dependencies{Tenants: tenants})

		_, deniedErr := svc.GetPreferences(ctx, userID, &tenantID)
		_ = apperrtest.RequireError(t, deniedErr, apperr.KindPermissionDenied, authctx.CodeForbidden)

		_, deletedErr := svc.GetPreferences(ctx, userID, &deletedTenantID)
		_ = apperrtest.RequireError(t, deletedErr, apperr.KindPermissionDenied, authctx.CodeForbidden)

		unknownTenantID := uuid.NewV7()
		_, unknownErr := svc.GetPreferences(ctx, userID, &unknownTenantID)
		_ = apperrtest.RequireError(t, unknownErr, apperr.KindPermissionDenied, authctx.CodeForbidden)

		tenants.SetMember(iampub.TenantIDFromUUID(tenantID), iampub.UserIDFromUUID(userID), true)
		tenants.SetCheckErr(apperr.New(apperr.KindInternal, public.CodeStoreFailed, "iam store unavailable"))
		_, checkErr := svc.GetPreferences(ctx, userID, &tenantID)
		_ = apperrtest.RequireError(t, checkErr, apperr.KindInternal, public.CodeStoreFailed)
	})

	t.Run("event payload syntax and missing entity guards", func(t *testing.T) {
		t.Parallel()
		svc := service.New(service.Options{}, service.Dependencies{})

		badJSON := []byte(`{not-json`)
		err := svc.HandleUserDeletedTx(ctx, db.GlobalTx{}, kernelevents.StoredEvent{ID: uuid.NewV7(), Payload: badJSON})
		_ = apperrtest.RequireViolation(t, err, "payload", apperr.ViolationInvalidSyntax)

		err = svc.HandleUserDeletedTx(ctx, db.GlobalTx{}, kernelevents.StoredEvent{ID: uuid.NewV7()})
		_ = apperrtest.RequireViolation(t, err, "user_id", apperr.ViolationRequired)

		err = svc.HandleTenantDeleted(ctx, kernelevents.StoredEvent{ID: uuid.NewV7(), Payload: badJSON})
		_ = apperrtest.RequireViolation(t, err, "payload", apperr.ViolationInvalidSyntax)

		err = svc.HandleTenantDeleted(ctx, kernelevents.StoredEvent{ID: uuid.NewV7()})
		_ = apperrtest.RequireViolation(t, err, "tenant_id", apperr.ViolationRequired)

		err = svc.HandleSecurityAlert(ctx, kernelevents.StoredEvent{ID: uuid.NewV7(), Payload: badJSON})
		_ = apperrtest.RequireViolation(t, err, "payload", apperr.ViolationInvalidSyntax)

		// Zero UserID security alert is skipped cleanly without DB access.
		if skipErr := svc.HandleSecurityAlert(ctx, kernelevents.StoredEvent{ID: uuid.NewV7(), Payload: []byte(`{}`)}); skipErr != nil {
			t.Fatalf("HandleSecurityAlert(zero user) = %v, want nil", skipErr)
		}

		// Missing persistence fails cleanly on purge.
		_, purgeErr := svc.PurgeAgedInboxBatch(ctx, time.Now().UTC(), 10)
		_ = apperrtest.RequireError(t, purgeErr, apperr.KindInternal, public.CodeStoreFailed)
	})
}
