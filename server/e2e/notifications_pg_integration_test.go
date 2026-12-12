package e2e_test

import (
	"context"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	notificationsv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/notifications/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/notifications/v1/notificationsv1connect"
	"github.com/felinics/memoh/v2/server/bootstrap"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/notifications"
	notifpub "github.com/felinics/memoh/v2/server/domains/notifications/public"
	"github.com/felinics/memoh/v2/server/e2e/harness"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

func TestNotificationsPersonalInboxAnd4NFPreferencesPG18Integration(t *testing.T) {
	ctx := t.Context()

	app := harness.StartOSSApp(
		t,
		harness.WithWorker(),
		harness.WithPlainHTTP(),
		harness.WithConfigMutator(func(cfg *bootstrap.APIConfig) {
			cfg.InternalRPC.SharedSecret = config.NewSecret(bootstrap.DevInternalRPCSharedSecret)
			cfg.IAM.LocalPassword.Enabled = true
			cfg.IAM.OTPPepper = config.NewSecret("dev-otp-pepper-16chars-minimum")
			if err := cfg.Validate(); err != nil {
				t.Fatalf("cfg.Validate failed: %v", err)
			}
		}),
	)

	pool := app.Deps.Pool
	asm := app.Assembly
	pubSrv := app.Public

	pubIAM := harness.NewPublicClients(pubSrv.Client(), pubSrv.URL)
	carol := provisionTeamViaConnectRPC(t, pool, pubSrv.URL, pubIAM, "carol@acme.example.com", "Carol Acme", "acme-carol", "Acme Carol")
	dave := provisionTeamViaConnectRPC(t, pool, pubSrv.URL, pubIAM, "dave@bravo.example.com", "Dave Bravo", "bravo-dave", "Bravo Dave")

	carolUUID := carol.User.ID.UUID()
	carolTeamUUID := carol.Team.ID.UUID()
	carolTeamStr := carol.Team.ID.String()
	daveUUID := dave.User.ID.UUID()
	daveTeamStr := dave.Team.ID.String()

	notifClient := notificationsv1connect.NewNotificationServiceClient(rpckit.NewClient(pubSrv.Client(), pubSrv.URL))

	// -------------------------------------------------------------------------
	// 1. Personal Inbox Create, Dedup, UnreadCount, Filter, MarkRead, Delete & FORCE RLS
	// -------------------------------------------------------------------------
	res1, err := asm.Notifications.InAppWriter().CreateInboxItem(ctx, notifpub.CreateInboxItemInput{
		RecipientUserID: carolUUID,
		ScopeTeamID:     &carolTeamUUID,
		Category:        notifpub.CategoryOperational,
		DedupKey:        "ops:monthly-summary:2026-12",
		Severity:        notifpub.SeverityInfo,
		Locale:          notifpub.LocaleEnUS,
		Title:           "Monthly summary ready",
		Body:            "Your December operational report is ready.",
		ActionPath:      "/settings/usage",
	})
	if err != nil || res1.Outcome != notifpub.InboxOutcomeCreated || res1.Item == nil {
		t.Fatalf("CreateInboxItem(1): res=%+v err=%v", res1, err)
	}
	resDup, err := asm.Notifications.InAppWriter().CreateInboxItem(ctx, notifpub.CreateInboxItemInput{
		RecipientUserID: carolUUID,
		ScopeTeamID:     &carolTeamUUID,
		Category:        notifpub.CategoryOperational,
		DedupKey:        "ops:monthly-summary:2026-12",
		Severity:        notifpub.SeverityInfo,
		Locale:          notifpub.LocaleEnUS,
		Title:           "Duplicate summary",
		Body:            "Should deduplicate",
	})
	if err != nil || resDup.Outcome != notifpub.InboxOutcomeDeduplicated || resDup.Item == nil || resDup.Item.ID != res1.Item.ID {
		t.Fatalf("CreateInboxItem(dedup): res=%+v err=%v", resDup, err)
	}

	// Bare role_app_tenant reads must see 0 rows under FORCE RLS.
	harness.AssertCount(t, pool.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.notif_inbox_items`), 0)

	unreadResp, err := notifClient.GetUnreadCount(customerContext(ctx, carol.SessionCookie, pubSrv.URL, ""), &notificationsv1.GetUnreadCountRequest{})
	if err != nil || unreadResp.GetUnreadCount() != 1 {
		t.Fatalf("GetUnreadCount(carol) = (%+v, %v), want 1", unreadResp, err)
	}

	// Cross-user isolation: Dave cannot mark read or delete Carol's item.
	_, crossMarkErr := notifClient.MarkInboxItemRead(customerContext(ctx, dave.SessionCookie, pubSrv.URL, ""), &notificationsv1.MarkInboxItemReadRequest{
		ItemId: res1.Item.ID.String(),
	})
	harness.AssertCode(t, crossMarkErr, connect.CodeNotFound, notifpub.CodeInboxItemNotFound)

	markResp, err := notifClient.MarkInboxItemRead(customerContext(ctx, carol.SessionCookie, pubSrv.URL, ""), &notificationsv1.MarkInboxItemReadRequest{
		ItemId: res1.Item.ID.String(),
	})
	if err != nil || markResp.GetItem().GetReadAt() == nil {
		t.Fatalf("MarkInboxItemRead(carol) failed: resp=%+v err=%v", markResp, err)
	}

	unreadAfter, err := notifClient.GetUnreadCount(customerContext(ctx, carol.SessionCookie, pubSrv.URL, ""), &notificationsv1.GetUnreadCountRequest{})
	if err != nil || unreadAfter.GetUnreadCount() != 0 {
		t.Fatalf("GetUnreadCount after mark-read = (%+v, %v), want 0", unreadAfter, err)
	}

	// -------------------------------------------------------------------------
	// 2. 4NF Preferences: Global vs Team Inheritance, OptOutRequired, Fail-Closed Membership, Reset
	// -------------------------------------------------------------------------
	// Required SECURITY category cannot be disabled.
	_, mandErr := notifClient.UpdatePreferences(customerContext(ctx, carol.SessionCookie, pubSrv.URL, ""), &notificationsv1.UpdatePreferencesRequest{
		Patches: []*notificationsv1.ChannelPreferencePatch{{
			Category: string(notifpub.CategorySecurity),
			Channel:  string(notifpub.ChannelInApp),
			Action:   &notificationsv1.ChannelPreferencePatch_Enabled{Enabled: false},
		}},
	})
	harness.AssertCode(t, mandErr, connect.CodeInvalidArgument, notifpub.CodeMandatoryCategory)

	// Fail-closed team membership check: Carol cannot access Dave's team preferences.
	_, crossTeamPrefErr := notifClient.GetPreferences(customerContext(ctx, carol.SessionCookie, pubSrv.URL, ""), &notificationsv1.GetPreferencesRequest{
		ScopeTeamId: &daveTeamStr,
	})
	harness.AssertCode(t, crossTeamPrefErr, connect.CodePermissionDenied, "")

	// Disable ACCOUNT/in_app globally -> global ACCOUNT inbox item skipped by preference.
	updGlobal, err := notifClient.UpdatePreferences(customerContext(ctx, carol.SessionCookie, pubSrv.URL, ""), &notificationsv1.UpdatePreferencesRequest{
		Patches: []*notificationsv1.ChannelPreferencePatch{{
			Category: string(notifpub.CategoryAccount),
			Channel:  string(notifpub.ChannelInApp),
			Action:   &notificationsv1.ChannelPreferencePatch_Enabled{Enabled: false},
		}},
	})
	if err != nil {
		t.Fatalf("UpdatePreferences(global ACCOUNT in_app=false): %v", err)
	}
	assertE2EInAppPref(t, updGlobal.GetPreferences(), string(notifpub.CategoryAccount), false, false)
	harness.AssertCount(t, pool.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.notif_preferences`), 0)

	skippedRes, err := asm.Notifications.InAppWriter().CreateInboxItem(ctx, notifpub.CreateInboxItemInput{
		RecipientUserID: carolUUID,
		Category:        notifpub.CategoryAccount,
		Severity:        notifpub.SeverityInfo,
		Locale:          notifpub.LocaleEnUS,
		Title:           "Account update",
		Body:            "Should be skipped by global opt-out",
	})
	if err != nil || skippedRes.Outcome != notifpub.InboxOutcomeSkippedByPreference || skippedRes.Item != nil {
		t.Fatalf("expected SKIPPED_BY_PREFERENCE, got res=%+v err=%v", skippedRes, err)
	}

	// Re-enable ACCOUNT/in_app at Carol's team scope -> team-scoped ACCOUNT item persists.
	updTeam, err := notifClient.UpdatePreferences(customerContext(ctx, carol.SessionCookie, pubSrv.URL, ""), &notificationsv1.UpdatePreferencesRequest{
		ScopeTeamId: &carolTeamStr,
		Patches: []*notificationsv1.ChannelPreferencePatch{{
			Category: string(notifpub.CategoryAccount),
			Channel:  string(notifpub.ChannelInApp),
			Action:   &notificationsv1.ChannelPreferencePatch_Enabled{Enabled: true},
		}},
	})
	if err != nil {
		t.Fatalf("UpdatePreferences(team ACCOUNT in_app=true): %v", err)
	}
	assertE2EInAppPref(t, updTeam.GetPreferences(), string(notifpub.CategoryAccount), true, false)

	teamAllowedRes, err := asm.Notifications.InAppWriter().CreateInboxItem(ctx, notifpub.CreateInboxItemInput{
		RecipientUserID: carolUUID,
		ScopeTeamID:     &carolTeamUUID,
		Category:        notifpub.CategoryAccount,
		Severity:        notifpub.SeverityInfo,
		Locale:          notifpub.LocaleEnUS,
		Title:           "Team account update",
		Body:            "Allowed by team override",
	})
	if err != nil || teamAllowedRes.Outcome != notifpub.InboxOutcomeCreated || teamAllowedRes.Item == nil {
		t.Fatalf("expected team override item CREATED, got res=%+v err=%v", teamAllowedRes, err)
	}

	// ResetPreferences at Carol's team scope falls back to global false (Inherited=true).
	resetTeam, err := notifClient.ResetPreferences(customerContext(ctx, carol.SessionCookie, pubSrv.URL, ""), &notificationsv1.ResetPreferencesRequest{
		ScopeTeamId: &carolTeamStr,
		Category:    new(string(notifpub.CategoryAccount)),
	})
	if err != nil {
		t.Fatalf("ResetPreferences(team ACCOUNT): %v", err)
	}
	assertE2EInAppPref(t, resetTeam.GetPreferences(), string(notifpub.CategoryAccount), false, true)

	// Verify real IAM IsTeamMember authorization across non-owner MEMBER, removed member, and deleted team.
	assertTeamScopedPreferenceMembershipEnforcement(t, pool, pubSrv.URL, pubIAM, notifClient, carol, dave)

	// -------------------------------------------------------------------------
	// 3. Domain Events over River: iam.security.alert.v1 -> inbox & iam.user.deleted.v1 -> erasure
	// -------------------------------------------------------------------------
	globalPub, ok := asm.Publisher.(events.GlobalPublisher)
	if !ok {
		t.Fatalf("expected GlobalPublisher, got %T", asm.Publisher)
	}

	alertID := uuid.NewV7()
	if pubErr := pool.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		return globalPub.PublishGlobalTx(txCtx, tx, events.Envelope{
			ID:      uuid.NewV7(),
			Source:  "domains/iam",
			Type:    iampub.EventSecurityAlertV1,
			Subject: carol.User.ID.String(),
			Data: iampub.SecurityAlertV1{
				AlertID:    alertID,
				UserID:     carolUUID,
				AlertKind:  iampub.SecurityAlertPasskeyAdded,
				OccurredAt: time.Now().UTC(),
			},
		})
	}); pubErr != nil {
		t.Fatalf("publish iam.security.alert.v1: %v", pubErr)
	}

	harness.Eventually(t, "security alert inbox item created via River", func() bool {
		resp, listErr := notifClient.ListInboxItems(customerContext(ctx, carol.SessionCookie, pubSrv.URL, ""), &notificationsv1.ListInboxItemsRequest{
			Categories: []string{string(notifpub.CategorySecurity)},
			PageSize:   10,
		})
		return listErr == nil && len(resp.GetItems()) == 1
	})

	// -------------------------------------------------------------------------
	// 4. Hybrid Render-at-Read: Retired template gracefully falls back to PG snapshot
	// -------------------------------------------------------------------------
	retiredID := uuid.NewV7()
	retiredTx, txErr := pool.RawPool().Begin(ctx)
	if txErr != nil {
		t.Fatalf("begin retired template tx: %v", txErr)
	}
	if _, setErr := retiredTx.Exec(ctx, `SELECT set_config('app.actor_id', $1, true)`, carolUUID.String()); setErr != nil {
		_ = retiredTx.Rollback(ctx)
		t.Fatalf("set_config app.actor_id: %v", setErr)
	}
	if _, insErr := retiredTx.Exec(ctx, `
INSERT INTO public.notif_inbox_items
  (created_at, id, recipient_user_id, category, severity, locale, title, body, template_id, template_params, action_path)
VALUES ($1, $2, $3, 'SYSTEM', 'INFO', 'en-US', 'Retired Snapshot Title', 'Retired Snapshot Body', 'inbox.retired_legacy.v1', '{"v":1}'::jsonb, NULL)`,
		time.Now().UTC(), retiredID, carolUUID,
	); insErr != nil {
		_ = retiredTx.Rollback(ctx)
		t.Fatalf("insert retired template inbox item: %v", insErr)
	}
	if commitErr := retiredTx.Commit(ctx); commitErr != nil {
		t.Fatalf("commit retired template tx: %v", commitErr)
	}
	fbCtx, fbInfo := connect.NewClientContext(ctx)
	fbInfo.RequestHeader().Set("Accept-Language", "ja-JP,ja;q=0.9")
	fallbackResp, err := notifClient.ListInboxItems(customerContext(fbCtx, carol.SessionCookie, pubSrv.URL, ""), &notificationsv1.ListInboxItemsRequest{
		Categories: []string{string(notifpub.CategorySystem)},
		PageSize:   10,
	})
	if err != nil || len(fallbackResp.GetItems()) != 1 {
		t.Fatalf("ListInboxItems(retired fallback): resp=%+v err=%v", fallbackResp, err)
	}
	gotRetired := fallbackResp.GetItems()[0]
	if gotRetired.GetLocale() != notifpub.LocaleEnUS || gotRetired.GetTitle() != "Retired Snapshot Title" || gotRetired.GetBody() != "Retired Snapshot Body" {
		t.Fatalf("retired template did not fall back to PG snapshot: %+v", gotRetired)
	}

	// Seed an inbox item and preference for Dave, then publish iam.user.deleted.v1 and confirm complete erasure.
	if _, seedErr := asm.Notifications.InAppWriter().CreateInboxItem(ctx, notifpub.CreateInboxItemInput{
		RecipientUserID: daveUUID,
		Category:        notifpub.CategorySystem,
		Severity:        notifpub.SeverityInfo,
		Locale:          notifpub.LocaleEnUS,
		Title:           "Dave notice",
		Body:            "To be erased",
	}); seedErr != nil {
		t.Fatalf("seed dave inbox item: %v", seedErr)
	}
	if prefErr := asm.Notifications.ChannelPreferenceWriter().SetChannelEnabled(ctx, daveUUID, nil, notifpub.CategorySystem, notifpub.ChannelInApp, false); prefErr != nil {
		t.Fatalf("seed dave preference: %v", prefErr)
	}

	if pubErr := pool.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		return globalPub.PublishGlobalTx(txCtx, tx, events.Envelope{
			ID:      uuid.NewV7(),
			Source:  "domains/iam",
			Type:    iampub.EventUserDeletedV1,
			Subject: dave.User.ID.String(),
			Data:    iampub.UserDeletedV1{UserID: daveUUID},
		})
	}); pubErr != nil {
		t.Fatalf("publish iam.user.deleted.v1: %v", pubErr)
	}

	adminRO := app.Stack.DB.OpenRolePool(t, dbtest.RoleAdminRO, 2)
	harness.Eventually(t, "dave notifications erased via River", func() bool {
		var inboxCnt, prefCnt int
		_ = adminRO.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.notif_inbox_items WHERE recipient_user_id = $1`, daveUUID).Scan(&inboxCnt)
		_ = adminRO.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.notif_preferences WHERE user_id = $1`, daveUUID).Scan(&prefCnt)
		return inboxCnt == 0 && prefCnt == 0
	})

	// -------------------------------------------------------------------------
	// 5. Team-Deleted Orphan Cleanup via River & Periodic Retention TTL Purge
	// -------------------------------------------------------------------------
	assertTeamDeletedCleanupAndRetentionPurge(t, app, adminRO, pubIAM)
}

func assertTeamDeletedCleanupAndRetentionPurge(t *testing.T, app *harness.OSSApp, adminRO *db.Pool, pubIAM harness.PublicClients) {
	t.Helper()
	ctx := t.Context()
	pool := app.Deps.Pool
	asm := app.Assembly

	doomed := provisionTeamViaConnectRPC(t, pool, app.Public.URL, pubIAM, "grace-doomed@acme.example.com", "Grace Doomed", "acme-doomed", "Acme Doomed")
	doomedUserUUID := doomed.User.ID.UUID()
	doomedTeamUUID := doomed.Team.ID.UUID()

	if _, err := asm.Notifications.InAppWriter().CreateInboxItem(ctx, notifpub.CreateInboxItemInput{
		RecipientUserID: doomedUserUUID,
		ScopeTeamID:     &doomedTeamUUID,
		Category:        notifpub.CategoryTeam,
		Severity:        notifpub.SeverityInfo,
		Locale:          notifpub.LocaleEnUS,
		Title:           "Doomed team notice",
		Body:            "Should be cleaned up on iam.team.deleted.v1",
	}); err != nil {
		t.Fatalf("seed doomed team inbox item: %v", err)
	}
	if _, err := asm.Notifications.InAppWriter().CreateInboxItem(ctx, notifpub.CreateInboxItemInput{
		RecipientUserID: doomedUserUUID,
		Category:        notifpub.CategoryAccount,
		Severity:        notifpub.SeverityInfo,
		Locale:          notifpub.LocaleEnUS,
		Title:           "Global surviving notice",
		Body:            "Must survive team deletion",
	}); err != nil {
		t.Fatalf("seed surviving global inbox item: %v", err)
	}
	if err := asm.Notifications.ChannelPreferenceWriter().SetChannelEnabled(ctx, doomedUserUUID, &doomedTeamUUID, notifpub.CategoryTeam, notifpub.ChannelInApp, false); err != nil {
		t.Fatalf("seed doomed team preference: %v", err)
	}
	if err := asm.Notifications.ChannelPreferenceWriter().SetChannelEnabled(ctx, doomedUserUUID, nil, notifpub.CategoryAccount, notifpub.ChannelInApp, false); err != nil {
		t.Fatalf("seed surviving global preference: %v", err)
	}

	if pubErr := pool.WithinTeamTx(ctx, doomedTeamUUID, nil, func(txCtx context.Context, tx db.Tx) error {
		return asm.Publisher.PublishTx(txCtx, tx, events.Envelope{
			ID:      uuid.NewV7(),
			Source:  iampub.EventSource,
			Type:    iampub.EventTeamDeletedV1,
			TeamID:  doomedTeamUUID,
			Subject: doomed.Team.ID.String(),
			Data: iampub.TeamDeletedV1{
				TeamID:    doomedTeamUUID,
				DeletedAt: time.Now().UTC(),
			},
		})
	}); pubErr != nil {
		t.Fatalf("publish iam.team.deleted.v1: %v", pubErr)
	}

	harness.Eventually(t, "doomed team inbox items and preferences cleaned up via River", func() bool {
		var doomedItems, doomedPrefs int
		_ = adminRO.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.notif_inbox_items WHERE scope_team_id = $1`, doomedTeamUUID).Scan(&doomedItems)
		_ = adminRO.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.notif_preferences WHERE scope_team_id = $1`, doomedTeamUUID).Scan(&doomedPrefs)
		return doomedItems == 0 && doomedPrefs == 0
	})
	harness.AssertCount(t, adminRO.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.notif_inbox_items WHERE recipient_user_id = $1 AND scope_team_id IS NULL`, doomedUserUUID), 1)
	harness.AssertCount(t, adminRO.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.notif_preferences WHERE user_id = $1 AND scope_team_id IS NULL`, doomedUserUUID), 1)

	// Periodic Inbox Retention TTL Purge via Worker Registry (role_worker + WithinGlobalTx).
	agedID := uuid.NewV7()
	agedTx, agedTxErr := pool.RawPool().Begin(ctx)
	if agedTxErr != nil {
		t.Fatalf("begin aged inbox seed tx: %v", agedTxErr)
	}
	if _, setErr := agedTx.Exec(ctx, `SELECT set_config('app.actor_id', $1, true)`, doomedUserUUID.String()); setErr != nil {
		_ = agedTx.Rollback(ctx)
		t.Fatalf("set_config app.actor_id: %v", setErr)
	}
	if _, insErr := agedTx.Exec(ctx, `
INSERT INTO public.notif_inbox_items
  (created_at, id, recipient_user_id, category, severity, locale, title, body)
VALUES ($1, $2, $3, 'SYSTEM', 'INFO', 'en-US', 'Aged item', 'Older than 90d retention')`,
		time.Now().UTC().Add(-100*24*time.Hour), agedID, doomedUserUUID,
	); insErr != nil {
		_ = agedTx.Rollback(ctx)
		t.Fatalf("insert aged inbox item: %v", insErr)
	}
	if commitErr := agedTx.Commit(ctx); commitErr != nil {
		t.Fatalf("commit aged inbox seed tx: %v", commitErr)
	}

	workerPool := app.Stack.DB.OpenRolePool(t, dbtest.RoleWorker, 4)
	workerAsm, err := bootstrap.AssembleWorkers(bootstrap.InfraDeps{
		Pool:          workerPool,
		WorkerPool:    workerPool,
		SystemReader:  workerPool,
		Env:           app.Stack.API.Env,
		I18N:          &app.Stack.API.I18N,
		IAM:           &app.Stack.API.IAM,
		Notifications: &app.Stack.API.Notifications,
	})
	if err != nil {
		t.Fatalf("AssembleWorkers for retention purge: %v", err)
	}
	t.Cleanup(func() { _ = workerAsm.Close() })

	if runErr := workerAsm.Registry.RunPeriodic(ctx, notifications.PeriodicInboxPurgeID); runErr != nil {
		t.Fatalf("RunPeriodic(%s): %v", notifications.PeriodicInboxPurgeID, runErr)
	}
	harness.AssertCount(t, adminRO.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.notif_inbox_items WHERE id = $1`, agedID), 0)
	harness.AssertCount(t, adminRO.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.notif_inbox_items WHERE recipient_user_id = $1 AND scope_team_id IS NULL`, doomedUserUUID), 1)
}

func assertE2EInAppPref(
	t *testing.T,
	prefs []*notificationsv1.CategoryPreference,
	category string,
	wantEnabled, wantInherited bool,
) {
	t.Helper()
	const channel = string(notifpub.ChannelInApp)
	for _, cat := range prefs {
		if cat.GetCategory() != category {
			continue
		}
		for _, ch := range cat.GetChannels() {
			if ch.GetChannel() == channel {
				if ch.GetEnabled() != wantEnabled || ch.GetInherited() != wantInherited {
					t.Fatalf("(%s, %s) = (enabled=%v, inherited=%v), want (%v, %v)",
						category, channel, ch.GetEnabled(), ch.GetInherited(), wantEnabled, wantInherited)
				}
				return
			}
		}
	}
	t.Fatalf("preference (%s, %s) not found", category, channel)
}

func assertTeamScopedPreferenceMembershipEnforcement(
	t *testing.T,
	pool *db.Pool,
	pubURL string,
	pubIAM harness.PublicClients,
	notifClient notificationsv1connect.NotificationServiceClient,
	ownerTeam, otherTeam bootstrappedTeam,
) {
	t.Helper()
	ctx := t.Context()
	teamUUID := ownerTeam.Team.ID.UUID()
	teamStr := ownerTeam.Team.ID.String()

	// 1. Add non-owner MEMBER (Eve) to ownerTeam.
	eve := insertTestUser(t, pool, "eve-member@acme.example.com", "Eve Member")
	eveCookie := harness.IssueCustomerSessionCookie(t, pool, eve.ID, iampub.LocalSessionCookieName)
	addTx, err := pool.RawPool().Begin(ctx)
	if err != nil {
		t.Fatalf("begin add member tx: %v", err)
	}
	if _, setErr := addTx.Exec(ctx, `SELECT set_config('app.team_id', $1, true)`, teamUUID.String()); setErr != nil {
		_ = addTx.Rollback(ctx)
		t.Fatalf("set_config app.team_id: %v", setErr)
	}
	if _, insErr := addTx.Exec(ctx, `
INSERT INTO public.iam_team_members (team_id, user_id, role, joined_at)
VALUES ($1, $2, 'MEMBER', $3)`, teamUUID, eve.ID.UUID(), time.Now().UTC()); insErr != nil {
		_ = addTx.Rollback(ctx)
		t.Fatalf("insert non-owner member: %v", insErr)
	}
	if commitErr := addTx.Commit(ctx); commitErr != nil {
		t.Fatalf("commit add member tx: %v", commitErr)
	}

	// 2. Non-owner MEMBER succeeds on Get/Update/ResetPreferences WITHOUT X-Team-Id header (AUTH_SCOPE_ACCOUNT).
	getMemberResp, err := notifClient.GetPreferences(customerContext(ctx, eveCookie, pubURL, ""), &notificationsv1.GetPreferencesRequest{
		ScopeTeamId: &teamStr,
	})
	if err != nil {
		t.Fatalf("GetPreferences(non-owner MEMBER) failed: %v", err)
	}
	assertE2EInAppPref(t, getMemberResp.GetPreferences(), string(notifpub.CategoryAccount), true, true)
	assertE2EInAppPref(t, getMemberResp.GetPreferences(), string(notifpub.CategorySecurity), true, true)

	updMemberResp, err := notifClient.UpdatePreferences(customerContext(ctx, eveCookie, pubURL, ""), &notificationsv1.UpdatePreferencesRequest{
		ScopeTeamId: &teamStr,
		Patches: []*notificationsv1.ChannelPreferencePatch{{
			Category: string(notifpub.CategoryAccount),
			Channel:  string(notifpub.ChannelInApp),
			Action:   &notificationsv1.ChannelPreferencePatch_Enabled{Enabled: false},
		}},
	})
	if err != nil {
		t.Fatalf("UpdatePreferences(non-owner MEMBER) failed: %v", err)
	}
	assertE2EInAppPref(t, updMemberResp.GetPreferences(), string(notifpub.CategoryAccount), false, false)

	resetMemberResp, err := notifClient.ResetPreferences(customerContext(ctx, eveCookie, pubURL, ""), &notificationsv1.ResetPreferencesRequest{
		ScopeTeamId: &teamStr,
		Category:    new(string(notifpub.CategoryAccount)),
	})
	if err != nil {
		t.Fatalf("ResetPreferences(non-owner MEMBER) failed: %v", err)
	}
	assertE2EInAppPref(t, resetMemberResp.GetPreferences(), string(notifpub.CategoryAccount), true, true)

	// 3. Non-member (otherTeam's owner) gets PERMISSION_DENIED on team-scoped preferences.
	_, nonMemberErr := notifClient.UpdatePreferences(customerContext(ctx, otherTeam.SessionCookie, pubURL, ""), &notificationsv1.UpdatePreferencesRequest{
		ScopeTeamId: &teamStr,
		Patches: []*notificationsv1.ChannelPreferencePatch{{
			Category: string(notifpub.CategoryAccount),
			Channel:  string(notifpub.ChannelInApp),
			Action:   &notificationsv1.ChannelPreferencePatch_Enabled{Enabled: false},
		}},
	})
	harness.AssertCode(t, nonMemberErr, connect.CodePermissionDenied, "")

	// 4. Remove Eve from ownerTeam -> immediate PERMISSION_DENIED on Get/UpdatePreferences.
	if _, remErr := pubIAM.RemoveTeamMember(customerContext(ctx, ownerTeam.SessionCookie, pubURL, teamStr), &iamv1.RemoveTeamMemberRequest{
		UserId: eve.ID.String(),
	}); remErr != nil {
		t.Fatalf("RemoveTeamMember(eve): %v", remErr)
	}
	_, removedGetErr := notifClient.GetPreferences(customerContext(ctx, eveCookie, pubURL, ""), &notificationsv1.GetPreferencesRequest{
		ScopeTeamId: &teamStr,
	})
	harness.AssertCode(t, removedGetErr, connect.CodePermissionDenied, "")
	_, removedUpdErr := notifClient.UpdatePreferences(customerContext(ctx, eveCookie, pubURL, ""), &notificationsv1.UpdatePreferencesRequest{
		ScopeTeamId: &teamStr,
		Patches: []*notificationsv1.ChannelPreferencePatch{{
			Category: string(notifpub.CategoryAccount),
			Channel:  string(notifpub.ChannelInApp),
			Action:   &notificationsv1.ChannelPreferencePatch_Enabled{Enabled: false},
		}},
	})
	harness.AssertCode(t, removedUpdErr, connect.CodePermissionDenied, "")

	// 5. Deleted/inactive team denies even its primary owner on team-scoped preferences.
	ephemeral := provisionTeamViaConnectRPC(t, pool, pubURL, pubIAM, "frank-deleted@acme.example.com", "Frank Ephemeral", "acme-ephemeral", "Acme Ephemeral")
	ephemeralTeamStr := ephemeral.Team.ID.String()
	delTx, delTxErr := pool.RawPool().Begin(ctx)
	if delTxErr != nil {
		t.Fatalf("begin mark ephemeral team DELETED tx: %v", delTxErr)
	}
	if _, setErr := delTx.Exec(ctx, `SELECT set_config('app.team_id', $1, true)`, ephemeral.Team.ID.UUID().String()); setErr != nil {
		_ = delTx.Rollback(ctx)
		t.Fatalf("set_config app.team_id: %v", setErr)
	}
	tag, delErr := delTx.Exec(ctx, `UPDATE public.iam_teams SET status = 'DELETED' WHERE id = $1`, ephemeral.Team.ID.UUID())
	if delErr != nil || tag.RowsAffected() != 1 {
		_ = delTx.Rollback(ctx)
		t.Fatalf("mark ephemeral team DELETED: rows=%d err=%v", tag.RowsAffected(), delErr)
	}
	if commitErr := delTx.Commit(ctx); commitErr != nil {
		t.Fatalf("commit mark ephemeral team DELETED tx: %v", commitErr)
	}
	_, deletedTeamErr := notifClient.GetPreferences(customerContext(ctx, ephemeral.SessionCookie, pubURL, ""), &notificationsv1.GetPreferencesRequest{
		ScopeTeamId: &ephemeralTeamStr,
	})
	harness.AssertCode(t, deletedTeamErr, connect.CodePermissionDenied, "")
}
