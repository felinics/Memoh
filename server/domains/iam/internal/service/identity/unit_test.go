package identity

import (
	"regexp"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/jobs/jobstest"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

func TestInitialPersonalTenantNamingDerivation(t *testing.T) {
	t.Parallel()

	svc := New(Deps{
		Settings: shared.CustomerSettings{
			SingleTenantName: "Memoh",
			SingleTenantSlug: "default",
		},
	})

	cases := []struct {
		name        string
		user        public.User
		decision    LoginDecision
		requested   string
		wantDisplay string
		wantSlugRe  string
	}{
		{
			name:        "explicit_tenant_display_name_wins",
			user:        public.User{DisplayName: "Alice", Email: "explicit@example.com"},
			requested:   "Acme Studio",
			wantDisplay: "Acme Studio",
			wantSlugRe:  `^acme-studio-[0-9a-hjkmnp-tv-z]{6}$`,
		},
		{
			name:        "ascii_display_name_derives_personal_tenant",
			user:        public.User{DisplayName: "Grace Hopper", Email: "confirm@example.com"},
			wantDisplay: "Grace Hopper's Team",
			wantSlugRe:  `^grace-hoppers-team-[0-9a-hjkmnp-tv-z]{6}$`,
		},
		{
			name:        "cjk_display_name_falls_back_to_ascii_email_local_slug",
			user:        public.User{DisplayName: "\u5f20\u4e09", Email: "zhangsan@example.com"},
			wantDisplay: "\u5f20\u4e09's Team",
			wantSlugRe:  `^zhangsan-[0-9a-hjkmnp-tv-z]{6}$`,
		},
		{
			name:        "max_byte_cjk_display_name_truncates_utf8_safely",
			user:        public.User{DisplayName: strings.Repeat("\u5f20", 85), Email: "longcjk@example.com"},
			wantDisplay: strings.Repeat("\u5f20", 82) + "'s Team",
			wantSlugRe:  `^longcjk-[0-9a-hjkmnp-tv-z]{6}$`,
		},
		{
			name:        "max_rune_ascii_display_name_capped_at_120",
			user:        public.User{DisplayName: strings.Repeat("a", 120), Email: "longascii@example.com"},
			wantDisplay: strings.Repeat("a", 113) + "'s Team",
			wantSlugRe:  `^a+-[0-9a-hjkmnp-tv-z]{6}$`,
		},
		{
			name:        "non_ascii_display_and_email_uses_personal_team_slug",
			user:        public.User{DisplayName: "\u674e\u56db", Email: "\u7528\u6237@example.com"},
			wantDisplay: "\u674e\u56db's Team",
			wantSlugRe:  `^personal-team-[0-9a-hjkmnp-tv-z]{6}$`,
		},
		{
			name:        "email_local_part_fallback_when_display_name_blank",
			user:        public.User{DisplayName: "", Email: "alex.chen@example.com"},
			wantDisplay: "alex.chen's Team",
			wantSlugRe:  `^alex-chens-team-[0-9a-hjkmnp-tv-z]{6}$`,
		},
		{
			name:        "configured_default_fallback_when_both_blank",
			user:        public.User{},
			wantDisplay: "Personal Team",
			wantSlugRe:  `^personal-team-[0-9a-hjkmnp-tv-z]{6}$`,
		},
		{
			name:        "single_tenant_bootstrap_uses_configured_slug",
			user:        public.User{DisplayName: "Founder", Email: "founder@example.com"},
			decision:    LoginDecision{SingleTenantBootstrap: true},
			wantDisplay: "Memoh",
			wantSlugRe:  `^default$`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			displayName, slug, err := svc.resolveInitialTenantIdentity(tc.user, tc.decision, tc.requested)
			if err != nil {
				t.Fatalf("resolveInitialTenantIdentity(%s) failed: %v", tc.name, err)
			}
			if displayName != tc.wantDisplay {
				t.Fatalf("displayName = %q, want %q", displayName, tc.wantDisplay)
			}
			if !regexp.MustCompile(tc.wantSlugRe).MatchString(slug) {
				t.Fatalf("slug = %q, want match %s", slug, tc.wantSlugRe)
			}
		})
	}
}

func TestIdentityPreDBValidationAndDisabledFeatureGuards(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	st := store.New()

	// 1. Disabled local password rejects register, login, change, and reset before touching DB.
	pwDisabledSvc := New(Deps{
		Store:    st,
		Clock:    shared.NewClock(func() time.Time { return now }),
		Settings: shared.CustomerSettings{LocalPasswordEnabled: false},
	})
	actor := public.SessionActor{UserID: public.NewUserID(), SessionID: uuid.NewV4()}

	_, err := pwDisabledSvc.RegisterWithPassword(t.Context(), public.RegisterWithPasswordInput{
		Email: "a@example.com", Password: "correct horse battery staple",
	})
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeAuthMethodDisabled)

	_, err = pwDisabledSvc.LoginWithPassword(t.Context(), public.LoginWithPasswordInput{
		Email: "a@example.com", Password: "correct horse battery staple",
	})
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeAuthMethodDisabled)

	err = pwDisabledSvc.ChangePassword(t.Context(), public.ChangePasswordInput{
		Actor: actor, NewPassword: "correct horse battery staple",
	})
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeAuthMethodDisabled)

	err = pwDisabledSvc.ResetPasswordByEmail(t.Context(), "a@example.com", "correct horse battery staple")
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeAuthMethodDisabled)

	// 2. Oversized or invalid UTF-8 login passwords fail closed symmetrically before DB lookup.
	pwEnabledSvc := New(Deps{
		Store: st,
		Rates: shared.NewRateGuard(redis.NewMemoryRateLimiter(), nil, shared.RateLimitSettings{
			PublicPerIP:    100,
			PublicPerEmail: 20,
		}),
		Clock: shared.NewClock(func() time.Time { return now }),
		Settings: shared.CustomerSettings{
			LocalPasswordEnabled: true,
			PasswordMinLength:    domain.DefaultPasswordMinLength,
			PasswordMaxLength:    domain.DefaultPasswordMaxLength,
			OTPPepper:            config.NewSecret("test-otp-pepper-minimum-16-chars"),
		},
	})
	oversized := strings.Repeat("a", domain.MaxPasswordMaxLength*4+1)
	for _, badPW := range []string{"", oversized, "bad\xffutf8-password"} {
		_, loginErr := pwEnabledSvc.LoginWithPassword(t.Context(), public.LoginWithPasswordInput{
			Email: "user@example.com", Password: badPW,
		})
		_ = apperrtest.RequireError(t, loginErr, apperr.KindUnauthenticated, public.CodeInvalidCredentials)
	}

	// 3. Disabled avatars & mailer fail cleanly before DB lookup.
	_, err = pwEnabledSvc.UploadMyAvatar(t.Context(), public.UploadMyAvatarInput{UserID: actor.UserID, ImageData: []byte("x")})
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeAvatarUploadDisabled)
	_, err = pwEnabledSvc.DeleteMyAvatar(t.Context(), actor.UserID)
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeAvatarUploadDisabled)

	_, err = pwEnabledSvc.SendEmailOTP(t.Context(), public.SendEmailOTPInput{Email: "user@example.com"}, "en")
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeEmailDeliveryUnavailable)
	_, err = pwEnabledSvc.BeginEmailChange(t.Context(), actor, "new@example.com", "198.51.100.1")
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeEmailDeliveryUnavailable)
	_, err = pwEnabledSvc.ConfirmEmailChange(t.Context(), actor, public.EmailChangeProof{RequestID: uuid.NewV7(), NewCode: "123456"})
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeEmailDeliveryUnavailable)

	// 4. Zero-ID lifecycle reads fail with InvalidInput before DB lookup.
	_, err = pwEnabledSvc.GetTenantLifecycleState(t.Context(), public.TenantID{})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	_, err = pwEnabledSvc.GetUserLifecycleState(t.Context(), public.UserID{})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
}

func TestEnqueueAvatarDeleteTxImmediateVsDelayed(t *testing.T) {
	t.Parallel()

	if shared.AvatarReplaceDeleteDelay != 10*time.Minute {
		t.Fatalf("AvatarReplaceDeleteDelay = %v, want 10m", shared.AvatarReplaceDeleteDelay)
	}

	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	enq := jobstest.NewFakeEnqueuer(nil)
	svc := New(Deps{Jobs: enq})

	delayedKey := "users/" + public.NewUserID().String() + "/" + uuid.NewV7().String() + ".webp"
	immediateKey := "users/" + public.NewUserID().String() + "/" + uuid.NewV7().String() + ".webp"

	if err := svc.enqueueAvatarDeleteTx(t.Context(), nil, delayedKey, now.Add(shared.AvatarReplaceDeleteDelay)); err != nil {
		t.Fatalf("enqueueAvatarDeleteTx(delayed) failed: %v", err)
	}
	if err := svc.enqueueAvatarDeleteTx(t.Context(), nil, immediateKey, time.Time{}); err != nil {
		t.Fatalf("enqueueAvatarDeleteTx(immediate) failed: %v", err)
	}
	if err := svc.enqueueAvatarDeleteTx(t.Context(), nil, "", now.Add(shared.AvatarReplaceDeleteDelay)); err != nil {
		t.Fatalf("enqueueAvatarDeleteTx(empty key) failed: %v", err)
	}

	items := enq.Enqueued()
	if len(items) != 2 {
		t.Fatalf("enqueued %d jobs, want 2", len(items))
	}
	if args, ok := items[0].Args.(shared.AvatarDeleteJobArgs); !ok || args.ObjectKey != delayedKey {
		t.Fatalf("job[0] args = %#v, want %q", items[0].Args, delayedKey)
	}
	if items[0].Opts == nil || !items[0].Opts.ScheduledAt.Equal(now.Add(shared.AvatarReplaceDeleteDelay)) {
		t.Fatalf("job[0] Opts = %+v, want ScheduledAt=%v", items[0].Opts, now.Add(shared.AvatarReplaceDeleteDelay))
	}
	if args, ok := items[1].Args.(shared.AvatarDeleteJobArgs); !ok || args.ObjectKey != immediateKey {
		t.Fatalf("job[1] args = %#v, want %q", items[1].Args, immediateKey)
	}
	if items[1].Opts != nil && !items[1].Opts.ScheduledAt.IsZero() {
		t.Fatalf("job[1] Opts = %+v, want immediate (zero ScheduledAt)", items[1].Opts)
	}
}
