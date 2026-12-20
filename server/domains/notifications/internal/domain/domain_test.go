package domain_test

import (
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/notifications/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/notifications/public"
	notifspi "github.com/felinics/memoh/v2/server/domains/notifications/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	portalurl "github.com/felinics/memoh/v2/server/kernel/weburl/portal"
)

func TestNewInboxItemValidationAndExplicitSeverity(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	userID := uuid.NewV7()
	tenantID := uuid.NewV7()

	item, err := domain.NewInboxItem(public.CreateInboxItemInput{
		RecipientUserID: userID,
		ScopeTenantID:   &tenantID,
		Category:        public.CategorySecurity,
		Severity:        public.SeverityCritical,
		Locale:          public.LocaleEnUS,
		Title:           "  New passkey added  ",
		Body:            "  A new passkey was registered.  ",
		ActionPath:      "/settings/security?tab=passkeys",
	}, public.LocaleEnUS, now)
	if err != nil {
		t.Fatalf("NewInboxItem valid input failed: %v", err)
	}
	if item.Severity != public.SeverityCritical {
		t.Fatalf("severity = %q, want CRITICAL", item.Severity)
	}
	if item.Title != "New passkey added" || item.Body != "A new passkey was registered." {
		t.Fatalf("unexpected trimmed title/body: %+v", item)
	}
	if item.ActionPath != "/settings/security?tab=passkeys" {
		t.Fatalf("action_path = %q", item.ActionPath)
	}
	if item.ScopeTenantID == nil || *item.ScopeTenantID != tenantID {
		t.Fatalf("scope_tenant_id = %v, want %v", item.ScopeTenantID, tenantID)
	}

	// Zero UUID scope_tenant_id normalizes to nil.
	nilUUID := uuid.Nil()
	globalItem, err := domain.NewInboxItem(public.CreateInboxItemInput{
		RecipientUserID: userID,
		ScopeTenantID:   &nilUUID,
		Category:        public.CategorySystem,
		Severity:        public.SeverityInfo,
		Title:           "Hello",
		Body:            "World",
	}, public.LocaleEnUS, now)
	if err != nil {
		t.Fatalf("NewInboxItem with zero ScopeTenantID failed: %v", err)
	}
	if globalItem.ScopeTenantID != nil {
		t.Fatalf("expected nil ScopeTenantID for zero UUID, got %v", globalItem.ScopeTenantID)
	}

	// Missing severity must fail explicitly (no silent INFO fallback).
	invalidCases := []struct {
		name      string
		in        public.CreateInboxItemInput
		wantField string
		wantCode  string
		paramKey  string
		paramVal  string
	}{
		{
			name: "missing severity",
			in: public.CreateInboxItemInput{
				RecipientUserID: userID,
				Category:        public.CategorySystem,
				Title:           "Title",
				Body:            "Body",
			},
			wantField: "severity",
			wantCode:  apperr.ViolationRequired,
		},
		{
			name: "invalid severity",
			in: public.CreateInboxItemInput{
				RecipientUserID: userID,
				Category:        public.CategorySystem,
				Severity:        "EXTREME",
				Title:           "Title",
				Body:            "Body",
			},
			wantField: "severity",
			wantCode:  apperr.ViolationInvalidEnum,
		},
		{
			name: "nil recipient",
			in: public.CreateInboxItemInput{
				Category: public.CategorySystem,
				Severity: public.SeverityInfo,
				Title:    "Title",
				Body:     "Body",
			},
			wantField: "recipient_user_id",
			wantCode:  apperr.ViolationRequired,
		},
		{
			name: "invalid action path protocol relative",
			in: public.CreateInboxItemInput{
				RecipientUserID: userID,
				Category:        public.CategorySystem,
				Severity:        public.SeverityInfo,
				Title:           "Title",
				Body:            "Body",
				ActionPath:      "//evil.example/phish",
			},
			wantField: "action_path",
			wantCode:  apperr.ViolationInvalidFormat,
		},
		{
			name: "invalid action path external url",
			in: public.CreateInboxItemInput{
				RecipientUserID: userID,
				Category:        public.CategorySystem,
				Severity:        public.SeverityInfo,
				Title:           "Title",
				Body:            "Body",
				ActionPath:      "https://evil.example/phish",
			},
			wantField: "action_path",
			wantCode:  apperr.ViolationInvalidFormat,
		},
		{
			name: "invalid action path with crlf",
			in: public.CreateInboxItemInput{
				RecipientUserID: userID,
				Category:        public.CategorySystem,
				Severity:        public.SeverityInfo,
				Title:           "Title",
				Body:            "Body",
				ActionPath:      "/ok\r\nHeader: bad",
			},
			wantField: "action_path",
			wantCode:  apperr.ViolationInvalidCharacters,
		},
		{
			name: "invalid action path with nul byte",
			in: public.CreateInboxItemInput{
				RecipientUserID: userID,
				Category:        public.CategorySystem,
				Severity:        public.SeverityInfo,
				Title:           "Title",
				Body:            "Body",
				ActionPath:      "/settings\x00/security",
			},
			wantField: "action_path",
			wantCode:  apperr.ViolationInvalidCharacters,
		},
		{
			name: "invalid action path with c0 control rune",
			in: public.CreateInboxItemInput{
				RecipientUserID: userID,
				Category:        public.CategorySystem,
				Severity:        public.SeverityInfo,
				Title:           "Title",
				Body:            "Body",
				ActionPath:      "/settings\x0b/security",
			},
			wantField: "action_path",
			wantCode:  apperr.ViolationInvalidCharacters,
		},
		{
			name: "invalid action path with del control rune",
			in: public.CreateInboxItemInput{
				RecipientUserID: userID,
				Category:        public.CategorySystem,
				Severity:        public.SeverityInfo,
				Title:           "Title",
				Body:            "Body",
				ActionPath:      "/settings\x7f",
			},
			wantField: "action_path",
			wantCode:  apperr.ViolationInvalidCharacters,
		},
		{
			name: "invalid action path with invalid utf8",
			in: public.CreateInboxItemInput{
				RecipientUserID: userID,
				Category:        public.CategorySystem,
				Severity:        public.SeverityInfo,
				Title:           "Title",
				Body:            "Body",
				ActionPath:      "/settings/\xff/bad",
			},
			wantField: "action_path",
			wantCode:  apperr.ViolationInvalidCharacters,
		},
		{
			name: "invalid action path with backslash",
			in: public.CreateInboxItemInput{
				RecipientUserID: userID,
				Category:        public.CategorySystem,
				Severity:        public.SeverityInfo,
				Title:           "Title",
				Body:            "Body",
				ActionPath:      "/settings\\evil",
			},
			wantField: "action_path",
			wantCode:  apperr.ViolationInvalidFormat,
		},
		{
			name: "invalid action path exceeding 2048 bytes",
			in: public.CreateInboxItemInput{
				RecipientUserID: userID,
				Category:        public.CategorySystem,
				Severity:        public.SeverityInfo,
				Title:           "Title",
				Body:            "Body",
				ActionPath:      "/" + strings.Repeat("a", 2048),
			},
			wantField: "action_path",
			wantCode:  apperr.ViolationMaxLength,
			paramKey:  "max",
			paramVal:  "2048",
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, createErr := domain.NewInboxItem(tc.in, public.LocaleEnUS, now)
			_ = apperrtest.RequireError(t, createErr, apperr.KindInvalidInput, public.CodeInvalidInput)
			if tc.paramKey != "" {
				_ = apperrtest.RequireViolationWithParam(t, createErr, tc.wantField, tc.wantCode, tc.paramKey, tc.paramVal)
			} else {
				_ = apperrtest.RequireViolation(t, createErr, tc.wantField, tc.wantCode)
			}
		})
	}

	// Multiple missing fields are aggregated via Validator.
	_, multiErr := domain.NewInboxItem(public.CreateInboxItemInput{}, public.LocaleEnUS, now)
	_ = apperrtest.RequireViolations(t, multiErr, 5)
	_ = apperrtest.RequireViolation(t, multiErr, "recipient_user_id", apperr.ViolationRequired)
	_ = apperrtest.RequireViolation(t, multiErr, "category", apperr.ViolationRequired)
	_ = apperrtest.RequireViolation(t, multiErr, "severity", apperr.ViolationRequired)
	_ = apperrtest.RequireViolation(t, multiErr, "title", apperr.ViolationRequired)
	_ = apperrtest.RequireViolation(t, multiErr, "body", apperr.ViolationRequired)
}

func TestUserPreferences4NFInheritanceAndSingleChannelIsolation(t *testing.T) {
	t.Parallel()

	const chPush public.Channel = "push"
	userID := uuid.NewV7()
	tenantID := uuid.NewV7()
	t1 := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Hour)

	cats, err := domain.NewCategoryRegistry()
	if err != nil {
		t.Fatalf("NewCategoryRegistry: %v", err)
	}
	channels, err := domain.NewChannelRegistry(notifspi.PreferenceChannel{
		Channel:        chPush,
		DefaultEnabled: true,
	})
	if err != nil {
		t.Fatalf("NewChannelRegistry: %v", err)
	}

	// Global row disables ACCOUNT/in_app; tenant row re-enables ACCOUNT/in_app while leaving ACCOUNT/push inherited.
	rows := []public.ChannelPreferenceEntry{
		{
			ID:        uuid.NewV7(),
			UserID:    userID,
			Category:  public.CategoryAccount,
			Channel:   public.ChannelInApp,
			Enabled:   false,
			UpdatedAt: t1,
		},
		{
			ID:            uuid.NewV7(),
			UserID:        userID,
			ScopeTenantID: &tenantID,
			Category:      public.CategoryAccount,
			Channel:       public.ChannelInApp,
			Enabled:       true,
			UpdatedAt:     t2,
		},
	}

	agg, err := domain.NewUserPreferences(userID, &tenantID, cats, channels, rows)
	if err != nil {
		t.Fatalf("NewUserPreferences: %v", err)
	}

	// Tenant scope sees tenant override for in_app (not inherited) and default for push (inherited).
	inAppView := findChannelView(t, agg.Views(), public.CategoryAccount, public.ChannelInApp)
	if !inAppView.Enabled || inAppView.Inherited || inAppView.UpdatedAt == nil || !inAppView.UpdatedAt.Equal(t2) {
		t.Fatalf("unexpected ACCOUNT/in_app view: %+v", inAppView)
	}
	pushView := findChannelView(t, agg.Views(), public.CategoryAccount, chPush)
	if !pushView.Enabled || !pushView.Inherited || pushView.UpdatedAt != nil {
		t.Fatalf("unexpected ACCOUNT/push view: %+v", pushView)
	}
	secView := findChannelView(t, agg.Views(), public.CategorySecurity, public.ChannelInApp)
	if !secView.Enabled || !secView.Inherited || secView.UpdatedAt != nil {
		t.Fatalf("unexpected SECURITY/in_app view: %+v", secView)
	}

	// Patch ONLY ACCOUNT/push = false; ACCOUNT/in_app must NOT be touched in Upserts/Deletes.
	t3 := t2.Add(time.Minute)
	plan, err := agg.ApplyPatches([]public.ChannelPreferencePatch{{
		Category: public.CategoryAccount,
		Channel:  chPush,
		Enabled:  new(false),
	}}, t3)
	if err != nil {
		t.Fatalf("ApplyPatches(single channel): %v", err)
	}
	if len(plan.Upserts) != 1 || plan.Upserts[0].Channel != chPush || plan.Upserts[0].Enabled {
		t.Fatalf("unexpected upserts: %+v", plan.Upserts)
	}
	if len(plan.Deletes) != 0 {
		t.Fatalf("expected 0 deletes, got %+v", plan.Deletes)
	}

	// Reset ACCOUNT/in_app at tenant scope: effective value falls back to global row (false)!
	resetPlan, err := agg.ApplyPatches([]public.ChannelPreferencePatch{{
		Category:       public.CategoryAccount,
		Channel:        public.ChannelInApp,
		ResetToDefault: true,
	}}, t3)
	if err != nil {
		t.Fatalf("ApplyPatches(reset): %v", err)
	}
	if len(resetPlan.Deletes) != 1 || resetPlan.Deletes[0].Channel != public.ChannelInApp {
		t.Fatalf("unexpected deletes: %+v", resetPlan.Deletes)
	}
	resetInAppView := findChannelView(t, agg.Views(), public.CategoryAccount, public.ChannelInApp)
	if resetInAppView.Enabled || !resetInAppView.Inherited {
		t.Fatalf("expected ACCOUNT/in_app falling back to global false (inherited), got %+v", resetInAppView)
	}

	// After setting push=false and resetting in_app on agg, only the push tenant override remains.
	resetAll := agg.ComputeResetCells(nil)
	if len(resetAll) != 1 || resetAll[0].Category != public.CategoryAccount || resetAll[0].Channel != chPush {
		t.Fatalf("unexpected ComputeResetCells(nil): %+v", resetAll)
	}

	// On a fresh aggregate with the original tenant in_app=true override over global in_app=false,
	// ComputeResetCells reports the removed tenant override and falls back to global false.
	freshAgg, err := domain.NewUserPreferences(userID, &tenantID, cats, channels, rows)
	if err != nil {
		t.Fatalf("NewUserPreferences(fresh): %v", err)
	}
	freshReset := freshAgg.ComputeResetCells(nil)
	if len(freshReset) != 1 || freshReset[0].Category != public.CategoryAccount || freshReset[0].Channel != public.ChannelInApp {
		t.Fatalf("unexpected fresh ComputeResetCells(nil): %+v", freshReset)
	}
	freshView := findChannelView(t, freshAgg.Views(), public.CategoryAccount, public.ChannelInApp)
	if freshView.Enabled || !freshView.Inherited {
		t.Fatalf("expected fresh ACCOUNT/in_app falling back to global false (inherited), got %+v", freshView)
	}
}

func TestUserPreferencesRejectsRequiredCategoriesAndMalformedPatches(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	userID := uuid.NewV7()
	agg, err := domain.NewUserPreferences(
		userID,
		nil,
		domain.MustDefaultCategoryRegistry(),
		domain.MustDefaultChannelRegistry(),
		nil,
	)
	if err != nil {
		t.Fatalf("NewUserPreferences: %v", err)
	}

	// Required categories cannot be modified.
	for _, cat := range []public.Category{public.CategorySecurity, public.CategoryServiceMandatory} {
		_, patchErr := agg.ApplyPatches([]public.ChannelPreferencePatch{{
			Category: cat,
			Channel:  public.ChannelInApp,
			Enabled:  new(false),
		}}, now)
		_ = apperrtest.RequireError(t, patchErr, apperr.KindInvalidInput, public.CodeMandatoryCategory)
		_ = apperrtest.RequireViolation(t, patchErr, "patches[0].category", apperr.ViolationNotAllowed)
	}

	// Malformed patches rejected cleanly.
	badBatches := []struct {
		name      string
		patches   []public.ChannelPreferencePatch
		wantField string
		wantCode  string
	}{
		{
			name: "unknown category",
			patches: []public.ChannelPreferencePatch{{
				Category: "UNKNOWN_CAT",
				Channel:  public.ChannelInApp,
				Enabled:  new(false),
			}},
			wantField: "patches[0].category",
			wantCode:  apperr.ViolationNotAllowed,
		},
		{
			name: "unknown channel",
			patches: []public.ChannelPreferencePatch{{
				Category: public.CategoryAccount,
				Channel:  "sms",
				Enabled:  new(false),
			}},
			wantField: "patches[0].channel",
			wantCode:  apperr.ViolationNotAllowed,
		},
		{
			name: "missing action",
			patches: []public.ChannelPreferencePatch{{
				Category: public.CategoryAccount,
				Channel:  public.ChannelInApp,
			}},
			wantField: "patches[0].action",
			wantCode:  apperr.ViolationRequired,
		},
		{
			name: "both enabled and reset set",
			patches: []public.ChannelPreferencePatch{{
				Category:       public.CategoryAccount,
				Channel:        public.ChannelInApp,
				Enabled:        new(false),
				ResetToDefault: true,
			}},
			wantField: "patches[0].action",
			wantCode:  apperr.ViolationConflict,
		},
		{
			name: "duplicate cell in batch",
			patches: []public.ChannelPreferencePatch{
				{Category: public.CategoryAccount, Channel: public.ChannelInApp, Enabled: new(false)},
				{Category: public.CategoryAccount, Channel: public.ChannelInApp, Enabled: new(true)},
			},
			wantField: "patches[1]",
			wantCode:  apperr.ViolationDuplicate,
		},
	}

	for _, tc := range badBatches {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, patchErr := agg.ApplyPatches(tc.patches, now)
			_ = apperrtest.RequireError(t, patchErr, apperr.KindInvalidInput, public.CodeInvalidInput)
			_ = apperrtest.RequireViolation(t, patchErr, tc.wantField, tc.wantCode)
		})
	}

	tooMany := make([]public.ChannelPreferencePatch, domain.MaxPreferencePatches+1)
	_, maxPatchErr := agg.ApplyPatches(tooMany, now)
	_ = apperrtest.RequireViolationWithParam(t, maxPatchErr, "patches", apperr.ViolationMaxItems, "max", "64")
}

func findChannelView(t *testing.T, views []public.CategoryPreferenceView, cat public.Category, ch public.Channel) public.ChannelPreferenceView {
	t.Helper()
	for _, v := range views {
		if v.Category != cat {
			continue
		}
		for _, cv := range v.Channels {
			if cv.Channel == ch {
				return cv
			}
		}
	}
	t.Fatalf("preference view for (%s, %s) not found", cat, ch)
	return public.ChannelPreferenceView{}
}

func TestSanitizeRelativeActionPathAcceptsCanonicalPortalDeepLinks(t *testing.T) {
	t.Parallel()

	validPaths := []string{
		portalurl.Login(""),
		portalurl.Login("/settings/account"),
		portalurl.Notifications(),
		portalurl.TenantInvite("mc_tinv_token_123"),
		"/settings/account?focus=account.security.mfa&tab=security&team_id=tnt_0195abc",
		"/settings/team?modal=invite&team_id=tnt_0195abc",
		"/notifications?filter=unread&tab=inbox&team_id=tnt_0195abc",
		"/settings/custom?focus=section.items&item=itm_0195abc&tab=history&team_id=tnt_0195abc",
		"/records/items/rec_0195abc?team_id=tnt_0195abc",
	}
	for _, raw := range validPaths {
		got, err := domain.SanitizeRelativeActionPath(raw)
		if err != nil {
			t.Errorf("SanitizeRelativeActionPath(%q) returned unexpected error: %v", raw, err)
		}
		if got != raw {
			t.Errorf("SanitizeRelativeActionPath(%q) = %q, want %q", raw, got, raw)
		}
	}

	for _, bad := range []string{
		"//evil.example/settings/account",
		"/\\evil.example/settings/account",
		"https://app.example.com/settings/account",
		"settings/account",
		"/settings/account\r\nX-Injected: 1",
		"/settings/account\x00",
	} {
		if _, err := domain.SanitizeRelativeActionPath(bad); err == nil {
			t.Errorf("expected SanitizeRelativeActionPath(%q) to fail", bad)
		}
	}
}
