package e2e_test

import (
	"testing"

	"connectrpc.com/connect/v2"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	notificationsv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/notifications/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/notifications/v1/notificationsv1connect"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	notifpub "github.com/felinics/memoh/v2/server/domains/notifications/public"
	"github.com/felinics/memoh/v2/server/e2e/harness"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

func TestI18nPostgres18RedisRiverIntegration(t *testing.T) {
	app := harness.StartOSSApp(t, harness.WithMemoryMailer(), harness.WithWorker())

	t.Run("anonymous_otp_accept_language_persists_user_locale_and_update_profile", func(t *testing.T) {
		browser := app.NewBrowser(t)
		const email = "zh-user@example.com"
		before := app.Mailer.Count()
		otpCtx, otpInfo := connect.NewClientContext(t.Context())
		otpInfo.RequestHeader().Set("Accept-Language", "zh-TW,zh;q=0.9,en;q=0.8")
		sent, err := browser.SendEmailOTP(harness.BrowserContext(otpCtx, browser), &iamv1.SendEmailOTPRequest{Email: email})
		challengeID := harness.Must(t, sent, err).GetChallengeId()
		otpMail := app.Mailer.WaitAuthOTP(t, before, email)
		if otpMail.Locale != "zh-HK" {
			t.Fatalf("OTP mail locale = %q, want zh-HK", otpMail.Locale)
		}

		login := harness.Complete(t, browser, &iamv1.VerifyEmailOTPRequest{
			Email:       email,
			ChallengeId: challengeID,
			Code:        otpMail.Code,
		})
		if login.GetUser().GetLocale() != "zh-HK" {
			t.Fatalf("expected persisted user locale zh-HK, got %q", login.GetUser().GetLocale())
		}

		meResp, err := browser.GetMe(t.Context(), &iamv1.GetMeRequest{})
		if harness.Must(t, meResp, err).GetUser().GetLocale() != "zh-HK" {
			t.Fatalf("expected GetMe locale zh-HK, got %q", meResp.GetUser().GetLocale())
		}

		_, badErr := browser.UpdateMyProfile(harness.BrowserContext(t.Context(), browser), &iamv1.UpdateMyProfileRequest{Locale: new("fr-FR")})
		harness.AssertCode(t, badErr, connect.CodeInvalidArgument, "")

		updResp, err := browser.UpdateMyProfile(harness.BrowserContext(t.Context(), browser), &iamv1.UpdateMyProfileRequest{
			DisplayName: new("Alice Updated"),
			Locale:      new("en-US"),
		})
		updatedUser := harness.Must(t, updResp, err).GetUser()
		if updatedUser.GetDisplayName() != "Alice Updated" || updatedUser.GetLocale() != "en-US" {
			t.Fatalf("unexpected UpdateMyProfile user: %+v", updatedUser)
		}

		// Stored user locale (en-US) must win over Accept-Language (zh-CN) when req.locale is empty.
		beforeEN := app.Mailer.Count()
		nextCtx, nextInfo := connect.NewClientContext(t.Context())
		nextInfo.RequestHeader().Set("Accept-Language", "zh-CN")
		nextResp, err := browser.SendEmailOTP(harness.BrowserContext(nextCtx, browser), &iamv1.SendEmailOTPRequest{Email: email})
		harness.Must(t, nextResp, err)
		enMail := app.Mailer.WaitAuthOTP(t, beforeEN, email)
		if enMail.Locale != "en-US" {
			t.Fatalf("second OTP mail locale = %q, want en-US", enMail.Locale)
		}
	})

	t.Run("tenant_invitation_uses_registered_invitee_locale_and_inviter_fallback", func(t *testing.T) {
		app.Flags.ReplaceSnapshot(nil, nil, nil)

		inviteeBrowser := app.NewBrowser(t)
		const inviteeEmail = "registered-invitee-zh@example.com"
		beforeZh := app.Mailer.Count()
		sentZh, err := inviteeBrowser.SendEmailOTP(harness.BrowserContext(t.Context(), inviteeBrowser), &iamv1.SendEmailOTPRequest{
			Email:  inviteeEmail,
			Locale: "zh-CN",
		})
		zhMail := app.Mailer.WaitAuthOTP(t, beforeZh, inviteeEmail)
		if zhMail.Locale != "zh-CN" {
			t.Fatalf("invitee OTP locale = %q, want zh-CN", zhMail.Locale)
		}
		_ = harness.Complete(t, inviteeBrowser, &iamv1.VerifyEmailOTPRequest{
			Email:       inviteeEmail,
			ChallengeId: harness.Must(t, sentZh, err).GetChallengeId(),
			Code:        zhMail.Code,
		})

		inviterBrowser := app.NewBrowser(t)
		inviterLogin := harness.LoginWithMailer(t, inviterBrowser, app.Mailer, "inviter-en@example.com", "")
		tenantID := inviterLogin.GetActiveTenantId()

		beforeInv1 := app.Mailer.Count()
		inv1Ctx, inv1Info := connect.NewClientContext(t.Context())
		inv1Info.RequestHeader().Set("Accept-Language", "en-US")
		inv1Resp, err := inviterBrowser.CreateTenantInvitation(harness.BrowserTenantContext(inv1Ctx, inviterBrowser, tenantID), &iamv1.CreateTenantInvitationRequest{
			Email: inviteeEmail,
			Role:  string(iampub.RoleMember),
		})
		if harness.Must(t, inv1Resp, err).GetInvitation().GetId() == "" {
			t.Fatal("expected invitation id")
		}
		invMail1 := app.Mailer.WaitTenantInvitation(t, beforeInv1, inviteeEmail)
		if invMail1.Locale != "zh-CN" {
			t.Fatalf("registered invitee invitation locale = %q, want zh-CN", invMail1.Locale)
		}

		_, err = inviterBrowser.UpdateMyProfile(harness.BrowserContext(t.Context(), inviterBrowser), &iamv1.UpdateMyProfileRequest{Locale: new("zh-CN")})
		if err != nil {
			t.Fatalf("UpdateMyProfile inviter failed: %v", err)
		}

		const unknownEmail = "unregistered-invitee@example.com"
		beforeInv2 := app.Mailer.Count()
		inv2Resp, err := inviterBrowser.CreateTenantInvitation(harness.BrowserTenantContext(t.Context(), inviterBrowser, tenantID), &iamv1.CreateTenantInvitationRequest{
			Email: unknownEmail,
			Role:  string(iampub.RoleMember),
		})
		if harness.Must(t, inv2Resp, err).GetInvitation().GetId() == "" {
			t.Fatal("expected second invitation id")
		}
		invMail2 := app.Mailer.WaitTenantInvitation(t, beforeInv2, unknownEmail)
		if invMail2.Locale != "zh-CN" {
			t.Fatalf("unregistered invitee fallback invitation locale = %q, want zh-CN", invMail2.Locale)
		}
	})

	t.Run("inbox_templated_security_alert_renders_at_read_with_snapshot_fallback", func(t *testing.T) {
		browser := app.NewBrowser(t)
		login := harness.LoginWithMailer(t, browser, app.Mailer, "inbox-i18n@example.com", "")
		userID, err := iampub.ParseUserUUID(login.GetUser().GetId())
		if err != nil {
			t.Fatalf("ParseUserUUID: %v", err)
		}

		// Write one templated security alert in en-US and one free-text snapshot item in en-US.
		tplRes, err := app.Assembly.Notifications.InAppWriter().CreateTemplatedInboxItem(t.Context(), notifpub.CreateTemplatedInboxItemInput{
			RecipientUserID: userID,
			Category:        notifpub.CategorySecurity,
			Severity:        notifpub.SeverityWarning,
			Locale:          notifpub.LocaleEnUS,
			Payload: notifpub.SecurityAlertInboxPayload{
				AlertKind:     notifpub.SecurityAlertPasskeyAdded,
				OccurredAtUTC: "2026-12-07T12:00:00Z",
			},
		})
		if err != nil || tplRes.Outcome != notifpub.InboxOutcomeCreated || tplRes.Item == nil {
			t.Fatalf("CreateTemplatedInboxItem(en-US): res=%+v err=%v", tplRes, err)
		}
		freeRes, err := app.Assembly.Notifications.InAppWriter().CreateInboxItem(t.Context(), notifpub.CreateInboxItemInput{
			RecipientUserID: userID,
			Category:        notifpub.CategoryAccount,
			Severity:        notifpub.SeverityInfo,
			Locale:          notifpub.LocaleEnUS,
			Title:           "Static Free-Text Notice",
			Body:            "Preserved verbatim across locale switches.",
		})
		if err != nil || freeRes.Outcome != notifpub.InboxOutcomeCreated || freeRes.Item == nil {
			t.Fatalf("CreateInboxItem(free-text): res=%+v err=%v", freeRes, err)
		}

		notifClient := notificationsv1connect.NewNotificationServiceClient(rpckit.NewClient(browser.Client, app.Public.URL))
		findByID := func(items []*notificationsv1.InboxItem, id string) *notificationsv1.InboxItem {
			for _, it := range items {
				if it.GetId() == id {
					return it
				}
			}
			t.Fatalf("inbox item %s not found in response", id)
			return nil
		}

		// 1. Read with Accept-Language: zh-CN -> historical templated item re-renders in zh-CN; free-text stays snapshot.
		ctxZh, infoZh := connect.NewClientContext(t.Context())
		infoZh.RequestHeader().Set("Accept-Language", "zh-CN,zh;q=0.9")
		respZh, err := notifClient.ListInboxItems(ctxZh, &notificationsv1.ListInboxItemsRequest{PageSize: 10})
		itemsZh := harness.Must(t, respZh, err).GetItems()
		tplZh := findByID(itemsZh, tplRes.Item.ID.String())
		freeZh := findByID(itemsZh, freeRes.Item.ID.String())
		if tplZh.GetLocale() != notifpub.LocaleZhCN || tplZh.GetTitle() == "" || tplZh.GetTitle() == tplRes.Item.Title {
			t.Fatalf("expected zh-CN live render distinct from en-US (%q), got %+v", tplRes.Item.Title, tplZh)
		}
		if freeZh.GetLocale() != notifpub.LocaleEnUS || freeZh.GetTitle() != "Static Free-Text Notice" {
			t.Fatalf("expected free-text snapshot unchanged under zh-CN read, got %+v", freeZh)
		}

		// 2. Switch to Accept-Language: ja-JP -> same historical item immediately re-renders in ja-JP.
		ctxJa, infoJa := connect.NewClientContext(t.Context())
		infoJa.RequestHeader().Set("Accept-Language", "ja-JP,ja;q=0.9")
		respJa, err := notifClient.ListInboxItems(ctxJa, &notificationsv1.ListInboxItemsRequest{PageSize: 10})
		itemsJa := harness.Must(t, respJa, err).GetItems()
		tplJa := findByID(itemsJa, tplRes.Item.ID.String())
		if tplJa.GetLocale() != notifpub.LocaleJaJP || tplJa.GetTitle() == tplZh.GetTitle() || tplJa.GetTitle() == tplRes.Item.Title {
			t.Fatalf("expected ja-JP live render distinct from en-US/zh-CN, got %+v", tplJa)
		}

		// 3. Update persisted user profile locale to zh-CN and read without Accept-Language -> profile locale applies.
		updResp, err := browser.UpdateMyProfile(harness.BrowserContext(t.Context(), browser), &iamv1.UpdateMyProfileRequest{
			Locale: new(notifpub.LocaleZhCN),
		})
		harness.Must(t, updResp, err)
		respProfile, err := notifClient.ListInboxItems(t.Context(), &notificationsv1.ListInboxItemsRequest{PageSize: 10})
		tplProfile := findByID(harness.Must(t, respProfile, err).GetItems(), tplRes.Item.ID.String())
		if tplProfile.GetLocale() != notifpub.LocaleZhCN || tplProfile.GetTitle() != tplZh.GetTitle() {
			t.Fatalf("expected profile locale zh-CN render matching %q, got %+v", tplZh.GetTitle(), tplProfile)
		}
	})
}
