package domain_test

import (
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
)

func TestRecentAt(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	const window = 5 * time.Minute

	timePtr := func(ts time.Time) *time.Time { return &ts }

	cases := []struct {
		name   string
		at     *time.Time
		window time.Duration
		want   bool
	}{
		{
			name:   "nil_timestamp",
			at:     nil,
			window: window,
			want:   false,
		},
		{
			name:   "zero_window",
			at:     timePtr(now),
			window: 0,
			want:   false,
		},
		{
			name:   "negative_window",
			at:     timePtr(now),
			window: -time.Second,
			want:   false,
		},
		{
			name:   "exact_lower_boundary",
			at:     timePtr(now.Add(-window)),
			window: window,
			want:   true,
		},
		{
			name:   "just_before_lower_boundary",
			at:     timePtr(now.Add(-window - time.Nanosecond)),
			window: window,
			want:   false,
		},
		{
			name:   "exact_now",
			at:     timePtr(now),
			window: window,
			want:   true,
		},
		{
			name:   "small_forward_skew",
			at:     timePtr(now.Add(50 * time.Millisecond)),
			window: window,
			want:   true,
		},
		{
			name:   "exact_upper_skew_boundary",
			at:     timePtr(now.Add(5 * time.Second)),
			window: window,
			want:   true,
		},
		{
			name:   "just_past_upper_skew_boundary",
			at:     timePtr(now.Add(5*time.Second + time.Nanosecond)),
			window: window,
			want:   false,
		},
		{
			name:   "far_future_rejected",
			at:     timePtr(now.Add(time.Hour)),
			window: window,
			want:   false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := domain.RecentAt(tc.at, now, tc.window); got != tc.want {
				t.Fatalf("RecentAt(%v, %v, %v) = %v, want %v", tc.at, now, tc.window, got, tc.want)
			}
		})
	}
}

func TestCheckStepUp(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	const window = 5 * time.Minute
	timePtr := func(ts time.Time) *time.Time { return &ts }

	cases := []struct {
		name    string
		at      *time.Time
		window  time.Duration
		wantErr bool
	}{
		{
			name:    "nil_rejected",
			at:      nil,
			window:  window,
			wantErr: true,
		},
		{
			name:    "non_positive_window_rejected",
			at:      timePtr(now),
			window:  0,
			wantErr: true,
		},
		{
			name:    "exact_lower_boundary_allowed",
			at:      timePtr(now.Add(-window)),
			window:  window,
			wantErr: false,
		},
		{
			name:    "expired_rejected",
			at:      timePtr(now.Add(-window - time.Nanosecond)),
			window:  window,
			wantErr: true,
		},
		{
			name:    "exact_now_allowed",
			at:      timePtr(now),
			window:  window,
			wantErr: false,
		},
		{
			name:    "forward_skew_allowed",
			at:      timePtr(now.Add(50 * time.Millisecond)),
			window:  window,
			wantErr: false,
		},
		{
			name:    "upper_skew_boundary_allowed",
			at:      timePtr(now.Add(5 * time.Second)),
			window:  window,
			wantErr: false,
		},
		{
			name:    "past_upper_skew_rejected",
			at:      timePtr(now.Add(5*time.Second + time.Nanosecond)),
			window:  window,
			wantErr: true,
		},
		{
			name:    "far_future_rejected",
			at:      timePtr(now.Add(time.Hour)),
			window:  window,
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := domain.CheckStepUp(tc.at, tc.window, now)
			if tc.wantErr {
				_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeStepUpRequired)
				return
			}
			if err != nil {
				t.Fatalf("CheckStepUp(%v, %v, %v) unexpected error: %v", tc.at, tc.window, now, err)
			}
		})
	}
}

func TestLoginRecoveryExpiresAtAndEligibility(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	const ttl = 5 * time.Minute
	stepped := now.Add(-time.Minute)
	longSessionExp := now.Add(time.Hour)
	shortSessionExp := now.Add(2 * time.Minute)
	wantNowPlusTTL := now.Add(ttl)
	wantNearExpiry := now.Add(time.Nanosecond)

	cases := []struct {
		name    string
		in      domain.LoginRecoveryEligibilityInput
		wantExp *time.Time
	}{
		{
			name: "fresh_aal1_at_now_allowed",
			in: domain.LoginRecoveryEligibilityInput{
				SessionAAL:             "AAL1",
				SessionCreatedAt:       now,
				SessionExpiresAt:       longSessionExp,
				HasStrongFactor:        true,
				RecoveryCodesRemaining: 10,
				ChallengeTTL:           ttl,
			},
			wantExp: &wantNowPlusTTL,
		},
		{
			name: "fresh_aal1_within_ttl_allowed",
			in: domain.LoginRecoveryEligibilityInput{
				SessionAAL:             "AAL1",
				SessionCreatedAt:       now.Add(-ttl + time.Nanosecond),
				SessionExpiresAt:       longSessionExp,
				HasStrongFactor:        true,
				RecoveryCodesRemaining: 1,
				ChallengeTTL:           ttl,
			},
			wantExp: &wantNearExpiry,
		},
		{
			name: "small_forward_clock_skew_clamped_to_now_plus_ttl",
			in: domain.LoginRecoveryEligibilityInput{
				SessionAAL:             "AAL1",
				SessionCreatedAt:       now.Add(5 * time.Second),
				SessionExpiresAt:       longSessionExp,
				HasStrongFactor:        true,
				RecoveryCodesRemaining: 5,
				ChallengeTTL:           ttl,
			},
			wantExp: &wantNowPlusTTL,
		},
		{
			name: "deadline_clamped_to_session_expires_at",
			in: domain.LoginRecoveryEligibilityInput{
				SessionAAL:             "AAL1",
				SessionCreatedAt:       now,
				SessionExpiresAt:       shortSessionExp,
				HasStrongFactor:        true,
				RecoveryCodesRemaining: 5,
				ChallengeTTL:           ttl,
			},
			wantExp: &shortSessionExp,
		},
		{
			name: "exact_ttl_boundary_expired",
			in: domain.LoginRecoveryEligibilityInput{
				SessionAAL:             "AAL1",
				SessionCreatedAt:       now.Add(-ttl),
				SessionExpiresAt:       longSessionExp,
				HasStrongFactor:        true,
				RecoveryCodesRemaining: 5,
				ChallengeTTL:           ttl,
			},
		},
		{
			name: "stale_old_device_session_rejected",
			in: domain.LoginRecoveryEligibilityInput{
				SessionAAL:             "AAL1",
				SessionCreatedAt:       now.Add(-2 * time.Hour),
				SessionExpiresAt:       longSessionExp,
				HasStrongFactor:        true,
				RecoveryCodesRemaining: 5,
				ChallengeTTL:           ttl,
			},
		},
		{
			name: "past_forward_clock_skew_rejected",
			in: domain.LoginRecoveryEligibilityInput{
				SessionAAL:             "AAL1",
				SessionCreatedAt:       now.Add(5*time.Second + time.Nanosecond),
				SessionExpiresAt:       longSessionExp,
				HasStrongFactor:        true,
				RecoveryCodesRemaining: 5,
				ChallengeTTL:           ttl,
			},
		},
		{
			name: "expired_session_rejected",
			in: domain.LoginRecoveryEligibilityInput{
				SessionAAL:             "AAL1",
				SessionCreatedAt:       now.Add(-time.Minute),
				SessionExpiresAt:       now,
				HasStrongFactor:        true,
				RecoveryCodesRemaining: 5,
				ChallengeTTL:           ttl,
			},
		},
		{
			name: "aal1_with_existing_step_up_rejected",
			in: domain.LoginRecoveryEligibilityInput{
				SessionAAL:             "AAL1",
				StepUpVerifiedAt:       &stepped,
				SessionCreatedAt:       now,
				SessionExpiresAt:       longSessionExp,
				HasStrongFactor:        true,
				RecoveryCodesRemaining: 5,
				ChallengeTTL:           ttl,
			},
		},
		{
			name: "aal2_session_rejected",
			in: domain.LoginRecoveryEligibilityInput{
				SessionAAL:             "AAL2",
				SessionCreatedAt:       now,
				SessionExpiresAt:       longSessionExp,
				HasStrongFactor:        true,
				RecoveryCodesRemaining: 5,
				ChallengeTTL:           ttl,
			},
		},
		{
			name: "no_strong_factor_rejected",
			in: domain.LoginRecoveryEligibilityInput{
				SessionAAL:             "AAL1",
				SessionCreatedAt:       now,
				SessionExpiresAt:       longSessionExp,
				HasStrongFactor:        false,
				RecoveryCodesRemaining: 5,
				ChallengeTTL:           ttl,
			},
		},
		{
			name: "no_remaining_recovery_codes_rejected",
			in: domain.LoginRecoveryEligibilityInput{
				SessionAAL:             "AAL1",
				SessionCreatedAt:       now,
				SessionExpiresAt:       longSessionExp,
				HasStrongFactor:        true,
				RecoveryCodesRemaining: 0,
				ChallengeTTL:           ttl,
			},
		},
		{
			name: "zero_created_at_rejected",
			in: domain.LoginRecoveryEligibilityInput{
				SessionAAL:             "AAL1",
				SessionCreatedAt:       time.Time{},
				SessionExpiresAt:       longSessionExp,
				HasStrongFactor:        true,
				RecoveryCodesRemaining: 5,
				ChallengeTTL:           ttl,
			},
		},
		{
			name: "non_positive_ttl_rejected",
			in: domain.LoginRecoveryEligibilityInput{
				SessionAAL:             "AAL1",
				SessionCreatedAt:       now,
				SessionExpiresAt:       longSessionExp,
				HasStrongFactor:        true,
				RecoveryCodesRemaining: 5,
				ChallengeTTL:           0,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gotExp := domain.LoginRecoveryExpiresAt(tc.in, now)
			err := domain.CheckLoginRecoveryEligibility(tc.in, now)
			if tc.wantExp == nil {
				if gotExp != nil {
					t.Fatalf("LoginRecoveryExpiresAt = %v, want nil", *gotExp)
				}
				_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeMFAExpired)
				return
			}
			if gotExp == nil || !gotExp.Equal(*tc.wantExp) || gotExp.Location() != time.UTC {
				t.Fatalf("LoginRecoveryExpiresAt = %v, want %v (UTC)", gotExp, *tc.wantExp)
			}
			if err != nil {
				t.Fatalf("CheckLoginRecoveryEligibility unexpected error: %v", err)
			}
		})
	}
}

func TestCheckStepUpForAssurance(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	const window = 5 * time.Minute
	recent := now.Add(-time.Minute)
	skewed := now.Add(50 * time.Millisecond)
	farFuture := now.Add(5*time.Second + time.Nanosecond)
	expired := now.Add(-window - time.Nanosecond)

	cases := []struct {
		name            string
		sessionAAL      string
		stepUpAt        *time.Time
		hasStrongFactor bool
		wantErr         bool
	}{
		{
			name:            "aal1_without_strong_factor_recent_allowed",
			sessionAAL:      "AAL1",
			stepUpAt:        &recent,
			hasStrongFactor: false,
			wantErr:         false,
		},
		{
			name:            "aal1_without_strong_factor_skewed_allowed",
			sessionAAL:      "AAL1",
			stepUpAt:        &skewed,
			hasStrongFactor: false,
			wantErr:         false,
		},
		{
			name:            "aal1_with_strong_factor_rejected",
			sessionAAL:      "AAL1",
			stepUpAt:        &recent,
			hasStrongFactor: true,
			wantErr:         true,
		},
		{
			name:            "aal2_with_strong_factor_recent_allowed",
			sessionAAL:      "AAL2",
			stepUpAt:        &recent,
			hasStrongFactor: true,
			wantErr:         false,
		},
		{
			name:            "aal2_with_strong_factor_skewed_allowed",
			sessionAAL:      "AAL2",
			stepUpAt:        &skewed,
			hasStrongFactor: true,
			wantErr:         false,
		},
		{
			name:            "aal2_without_strong_factor_recent_allowed",
			sessionAAL:      "AAL2",
			stepUpAt:        &recent,
			hasStrongFactor: false,
			wantErr:         false,
		},
		{
			name:            "aal2_with_strong_factor_expired_rejected",
			sessionAAL:      "AAL2",
			stepUpAt:        &expired,
			hasStrongFactor: true,
			wantErr:         true,
		},
		{
			name:            "aal2_with_strong_factor_far_future_rejected",
			sessionAAL:      "AAL2",
			stepUpAt:        &farFuture,
			hasStrongFactor: true,
			wantErr:         true,
		},
		{
			name:            "aal2_with_strong_factor_nil_rejected",
			sessionAAL:      "AAL2",
			stepUpAt:        nil,
			hasStrongFactor: true,
			wantErr:         true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := domain.CheckStepUpForAssurance(tc.sessionAAL, tc.stepUpAt, tc.hasStrongFactor, window, now)
			if tc.wantErr {
				_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeStepUpRequired)
				return
			}
			if err != nil {
				t.Fatalf("CheckStepUpForAssurance unexpected error: %v", err)
			}
		})
	}
}

func TestCheckEnrollmentForAssurance(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	const (
		firstFactorWindow = 10 * time.Minute
		stepUpWindow      = 5 * time.Minute
	)
	recentStepUp := now.Add(-time.Minute)
	skewedStepUp := now.Add(50 * time.Millisecond)

	cases := []struct {
		name             string
		sessionCreatedAt time.Time
		sessionAAL       string
		stepUpAt         *time.Time
		hasStrongFactor  bool
		wantErr          bool
	}{
		{
			name:             "first_factor_recent_session_without_step_up_allowed",
			sessionCreatedAt: now.Add(-5 * time.Minute),
			sessionAAL:       "AAL1",
			stepUpAt:         nil,
			hasStrongFactor:  false,
			wantErr:          false,
		},
		{
			name:             "first_factor_forward_skewed_session_allowed",
			sessionCreatedAt: now.Add(50 * time.Millisecond),
			sessionAAL:       "AAL1",
			stepUpAt:         nil,
			hasStrongFactor:  false,
			wantErr:          false,
		},
		{
			name:             "first_factor_upper_skew_boundary_session_allowed",
			sessionCreatedAt: now.Add(5 * time.Second),
			sessionAAL:       "AAL1",
			stepUpAt:         nil,
			hasStrongFactor:  false,
			wantErr:          false,
		},
		{
			name:             "first_factor_far_future_session_without_step_up_rejected",
			sessionCreatedAt: now.Add(5*time.Second + time.Nanosecond),
			sessionAAL:       "AAL1",
			stepUpAt:         nil,
			hasStrongFactor:  false,
			wantErr:          true,
		},
		{
			name:             "first_factor_far_future_session_falls_back_to_recent_step_up",
			sessionCreatedAt: now.Add(time.Hour),
			sessionAAL:       "AAL1",
			stepUpAt:         &recentStepUp,
			hasStrongFactor:  false,
			wantErr:          false,
		},
		{
			name:             "first_factor_expired_window_without_step_up_rejected",
			sessionCreatedAt: now.Add(-firstFactorWindow - time.Nanosecond),
			sessionAAL:       "AAL1",
			stepUpAt:         nil,
			hasStrongFactor:  false,
			wantErr:          true,
		},
		{
			name:             "first_factor_expired_window_falls_back_to_recent_step_up",
			sessionCreatedAt: now.Add(-firstFactorWindow - time.Minute),
			sessionAAL:       "AAL1",
			stepUpAt:         &recentStepUp,
			hasStrongFactor:  false,
			wantErr:          false,
		},
		{
			name:             "strong_factor_present_disables_first_factor_window",
			sessionCreatedAt: now,
			sessionAAL:       "AAL1",
			stepUpAt:         nil,
			hasStrongFactor:  true,
			wantErr:          true,
		},
		{
			name:             "strong_factor_present_rejects_aal1_step_up",
			sessionCreatedAt: now,
			sessionAAL:       "AAL1",
			stepUpAt:         &recentStepUp,
			hasStrongFactor:  true,
			wantErr:          true,
		},
		{
			name:             "strong_factor_present_accepts_aal2_step_up",
			sessionCreatedAt: now.Add(-time.Hour),
			sessionAAL:       "AAL2",
			stepUpAt:         &skewedStepUp,
			hasStrongFactor:  true,
			wantErr:          false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := domain.CheckEnrollmentForAssurance(
				tc.sessionCreatedAt,
				tc.sessionAAL,
				tc.stepUpAt,
				tc.hasStrongFactor,
				firstFactorWindow,
				stepUpWindow,
				now,
			)
			if tc.wantErr {
				_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeStepUpRequired)
				return
			}
			if err != nil {
				t.Fatalf("CheckEnrollmentForAssurance unexpected error: %v", err)
			}
		})
	}
}

func TestStepUpExpiresAt(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	const window = 5 * time.Minute
	longSessionExp := now.Add(time.Hour)
	tightSessionExp := now.Add(time.Minute)
	fixedOffset := time.FixedZone("UTC+8", 8*3600)

	timePtr := func(ts time.Time) *time.Time { return &ts }

	cases := []struct {
		name             string
		now              time.Time
		stepUpAt         *time.Time
		sessionExpiresAt time.Time
		window           time.Duration
		want             *time.Time
	}{
		{
			name:             "at_equals_now_returns_now_plus_window",
			stepUpAt:         timePtr(now),
			sessionExpiresAt: longSessionExp,
			window:           window,
			want:             timePtr(now.Add(window)),
		},
		{
			name:             "at_two_minutes_ago_returns_at_plus_window",
			stepUpAt:         timePtr(now.Add(-2 * time.Minute)),
			sessionExpiresAt: longSessionExp,
			window:           window,
			want:             timePtr(now.Add(3 * time.Minute)),
		},
		{
			name:             "exact_lower_boundary_returns_now",
			stepUpAt:         timePtr(now.Add(-window)),
			sessionExpiresAt: longSessionExp,
			window:           window,
			want:             timePtr(now),
		},
		{
			name:             "forward_skew_clamped_to_now_plus_window",
			stepUpAt:         timePtr(now.Add(50 * time.Millisecond)),
			sessionExpiresAt: longSessionExp,
			window:           window,
			want:             timePtr(now.Add(window)),
		},
		{
			name:             "forward_skew_with_non_utc_now_clamped_and_normalized_to_utc",
			now:              now.In(fixedOffset),
			stepUpAt:         timePtr(now.Add(50 * time.Millisecond).In(fixedOffset)),
			sessionExpiresAt: longSessionExp.In(fixedOffset),
			window:           window,
			want:             timePtr(now.Add(window)),
		},
		{
			name:             "exact_upper_skew_clamped_to_now_plus_window",
			stepUpAt:         timePtr(now.Add(5 * time.Second)),
			sessionExpiresAt: longSessionExp,
			window:           window,
			want:             timePtr(now.Add(window)),
		},
		{
			name:             "tighter_session_expiry_clamps_result",
			stepUpAt:         timePtr(now),
			sessionExpiresAt: tightSessionExp,
			window:           window,
			want:             timePtr(tightSessionExp),
		},
		{
			name:             "forward_skew_with_tighter_session_expiry_clamped_to_session",
			stepUpAt:         timePtr(now.Add(50 * time.Millisecond)),
			sessionExpiresAt: tightSessionExp.In(fixedOffset),
			window:           window,
			want:             timePtr(tightSessionExp),
		},
		{
			name:             "non_utc_input_normalized_to_utc",
			stepUpAt:         timePtr(now.Add(-time.Minute).In(fixedOffset)),
			sessionExpiresAt: longSessionExp.In(fixedOffset),
			window:           window,
			want:             timePtr(now.Add(4 * time.Minute)),
		},
		{
			name:             "session_expiring_at_now_returns_nil",
			stepUpAt:         timePtr(now),
			sessionExpiresAt: now,
			window:           window,
			want:             nil,
		},
		{
			name:             "expired_session_returns_nil",
			stepUpAt:         timePtr(now),
			sessionExpiresAt: now.Add(-time.Second),
			window:           window,
			want:             nil,
		},
		{
			name:             "nil_step_up_returns_nil",
			stepUpAt:         nil,
			sessionExpiresAt: longSessionExp,
			window:           window,
			want:             nil,
		},
		{
			name:             "expired_step_up_returns_nil",
			stepUpAt:         timePtr(now.Add(-window - time.Nanosecond)),
			sessionExpiresAt: longSessionExp,
			window:           window,
			want:             nil,
		},
		{
			name:             "far_future_step_up_returns_nil",
			stepUpAt:         timePtr(now.Add(5*time.Second + time.Nanosecond)),
			sessionExpiresAt: longSessionExp,
			window:           window,
			want:             nil,
		},
		{
			name:             "zero_window_returns_nil",
			stepUpAt:         timePtr(now),
			sessionExpiresAt: longSessionExp,
			window:           0,
			want:             nil,
		},
		{
			name:             "negative_window_returns_nil",
			stepUpAt:         timePtr(now),
			sessionExpiresAt: longSessionExp,
			window:           -time.Second,
			want:             nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tcNow := now
			if !tc.now.IsZero() {
				tcNow = tc.now
			}
			got := domain.StepUpExpiresAt(tc.stepUpAt, tc.sessionExpiresAt, tc.window, tcNow)
			if tc.want == nil {
				if got != nil {
					t.Fatalf("StepUpExpiresAt = %v, want nil", *got)
				}
				return
			}
			if got == nil {
				t.Fatalf("StepUpExpiresAt = nil, want %v", *tc.want)
			}
			if !got.Equal(*tc.want) || got.Location() != time.UTC {
				t.Fatalf("StepUpExpiresAt = %v (loc=%v), want %v (UTC)", *got, got.Location(), *tc.want)
			}
		})
	}
}
