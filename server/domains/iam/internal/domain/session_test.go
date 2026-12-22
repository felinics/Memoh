package domain_test

import (
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
)

func TestSlidingRenewalStep(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		idleTTL time.Duration
		want    time.Duration
	}{
		{name: "zero_disabled", idleTTL: 0, want: 0},
		{name: "negative_disabled", idleTTL: -time.Minute, want: 0},
		{name: "sub_four_seconds_clamps_to_one_second", idleTTL: 2 * time.Second, want: time.Second},
		{name: "sub_second_clamps_to_one_second", idleTTL: 200 * time.Millisecond, want: time.Second},
		{name: "one_hour_quarter", idleTTL: time.Hour, want: 15 * time.Minute},
		{name: "two_days_quarter", idleTTL: 48 * time.Hour, want: 12 * time.Hour},
		{name: "four_days_hits_24h_cap", idleTTL: 96 * time.Hour, want: 24 * time.Hour},
		{name: "seven_days_capped_at_24h", idleTTL: 168 * time.Hour, want: 24 * time.Hour},
		{name: "thirty_days_capped_at_24h", idleTTL: 720 * time.Hour, want: 24 * time.Hour},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := domain.SlidingRenewalStep(tc.idleTTL); got != tc.want {
				t.Fatalf("SlidingRenewalStep(%s) = %s, want %s", tc.idleTTL, got, tc.want)
			}
		})
	}
}

func TestComputeSlidingRenewal(t *testing.T) {
	t.Parallel()

	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	idle7d := 168 * time.Hour
	max30d := 720 * time.Hour

	cases := []struct {
		name       string
		now        time.Time
		expiresAt  time.Time
		absoluteAt time.Time
		idleTTL    time.Duration
		wantTarget time.Time
		wantDue    bool
	}{
		{
			name:       "disabled_zero_idle",
			now:        t0.Add(48 * time.Hour),
			expiresAt:  t0.Add(idle7d),
			absoluteAt: t0.Add(max30d),
			idleTTL:    0,
			wantDue:    false,
		},
		{
			name:       "already_expired_exact_boundary",
			now:        t0.Add(idle7d),
			expiresAt:  t0.Add(idle7d),
			absoluteAt: t0.Add(max30d),
			idleTTL:    idle7d,
			wantDue:    false,
		},
		{
			name:       "already_expired_past",
			now:        t0.Add(idle7d + time.Second),
			expiresAt:  t0.Add(idle7d),
			absoluteAt: t0.Add(max30d),
			idleTTL:    idle7d,
			wantDue:    false,
		},
		{
			name:       "idle_equals_max_never_renews",
			now:        t0.Add(48 * time.Hour),
			expiresAt:  t0.Add(idle7d),
			absoluteAt: t0.Add(idle7d),
			idleTTL:    idle7d,
			wantDue:    false,
		},
		{
			name:       "before_step_threshold_not_due",
			now:        t0.Add(24*time.Hour - time.Second),
			expiresAt:  t0.Add(idle7d),
			absoluteAt: t0.Add(max30d),
			idleTTL:    idle7d,
			wantDue:    false,
		},
		{
			name:       "at_exact_step_threshold_due",
			now:        t0.Add(24 * time.Hour),
			expiresAt:  t0.Add(idle7d),
			absoluteAt: t0.Add(max30d),
			idleTTL:    idle7d,
			wantTarget: t0.Add(idle7d + 24*time.Hour),
			wantDue:    true,
		},
		{
			name:       "mid_window_after_step_due",
			now:        t0.Add(36 * time.Hour),
			expiresAt:  t0.Add(idle7d),
			absoluteAt: t0.Add(max30d),
			idleTTL:    idle7d,
			wantTarget: t0.Add(idle7d + 36*time.Hour),
			wantDue:    true,
		},
		{
			name:       "tail_clamp_less_than_step_remaining_runs_once",
			now:        t0.Add(max30d - idle7d + 14*time.Hour),
			expiresAt:  t0.Add(max30d - 10*time.Hour),
			absoluteAt: t0.Add(max30d),
			idleTTL:    idle7d,
			wantTarget: t0.Add(max30d),
			wantDue:    true,
		},
		{
			name:       "tail_clamp_before_elapsed_step_waits",
			now:        t0.Add(max30d - idle7d + 13*time.Hour),
			expiresAt:  t0.Add(max30d - 10*time.Hour),
			absoluteAt: t0.Add(max30d),
			idleTTL:    idle7d,
			wantDue:    false,
		},
		{
			name:       "stops_permanently_once_at_absolute_cap",
			now:        t0.Add(max30d - time.Hour),
			expiresAt:  t0.Add(max30d),
			absoluteAt: t0.Add(max30d),
			idleTTL:    idle7d,
			wantDue:    false,
		},
		{
			name:       "config_lowered_never_shortens_live_session",
			now:        t0.Add(12 * time.Hour),
			expiresAt:  t0.Add(idle7d),
			absoluteAt: t0.Add(max30d),
			idleTTL:    24 * time.Hour,
			wantDue:    false,
		},
		{
			name:       "short_idle_window_quarter_step",
			now:        t0.Add(15 * time.Minute),
			expiresAt:  t0.Add(time.Hour),
			absoluteAt: t0.Add(12 * time.Hour),
			idleTTL:    time.Hour,
			wantTarget: t0.Add(75 * time.Minute),
			wantDue:    true,
		},
		{
			name:       "non_utc_inputs_normalized_to_utc",
			now:        t0.Add(24 * time.Hour).In(time.FixedZone("UTC+8", 8*3600)),
			expiresAt:  t0.Add(idle7d),
			absoluteAt: t0.Add(max30d),
			idleTTL:    idle7d,
			wantTarget: t0.Add(idle7d + 24*time.Hour),
			wantDue:    true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gotTarget, gotCutoff, gotDue := domain.ComputeSlidingRenewal(tc.now, tc.expiresAt, tc.absoluteAt, tc.idleTTL)
			if gotDue != tc.wantDue {
				t.Fatalf("ComputeSlidingRenewal() due = %v (target=%v cutoff=%v), want %v (target=%v)", gotDue, gotTarget, gotCutoff, tc.wantDue, tc.wantTarget)
			}
			if tc.wantDue {
				if !gotTarget.Equal(tc.wantTarget) || gotTarget.Location() != time.UTC {
					t.Fatalf("ComputeSlidingRenewal() target = %v (%v), want %v (UTC)", gotTarget, gotTarget.Location(), tc.wantTarget)
				}
				wantCutoff := tc.now.UTC().Add(tc.idleTTL).Add(-domain.SlidingRenewalStep(tc.idleTTL))
				if !gotCutoff.Equal(wantCutoff) || gotCutoff.Location() != time.UTC || tc.expiresAt.After(gotCutoff) {
					t.Fatalf("ComputeSlidingRenewal() cutoff = %v (%v), want %v (UTC) >= expiresAt %v", gotCutoff, gotCutoff.Location(), wantCutoff, tc.expiresAt)
				}
			} else if !gotTarget.IsZero() || !gotCutoff.IsZero() {
				t.Fatalf("ComputeSlidingRenewal() non-due target/cutoff = (%v, %v), want zero", gotTarget, gotCutoff)
			}
		})
	}
}
