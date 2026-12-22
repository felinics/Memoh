package credential

import (
	"crypto/sha256"
	"encoding/binary"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

func TestBuildSessionActivityRecorderRenewalBypassesTouchCap(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	svc := New(Deps{
		Clock: shared.NewClock(func() time.Time { return now }),
		Settings: shared.CustomerSettings{
			SessionIdleTTL: 24 * time.Hour,
			SessionMaxTTL:  72 * time.Hour,
		},
	})

	// Saturate the 4,096-entry touch throttle map so new touch-only digests are shed.
	for i := range credentialTouchLimit + 32 {
		var d [sha256.Size]byte
		binary.BigEndian.PutUint64(d[:8], uint64(i+1))
		svc.lastUsed.allow(d, now)
	}

	var touchDigest, renewDigest [sha256.Size]byte
	touchDigest[0] = 0xAA
	renewDigest[0] = 0xBB

	touchRow := store.ResolvedUserCredential{
		ID:                uuid.NewV4(),
		UserID:            public.NewUserID(),
		UserStatus:        public.UserActive,
		ExpiresAt:         now.Add(23 * time.Hour),
		AbsoluteExpiresAt: now.Add(72 * time.Hour),
		LastUsedAt:        new(now.Add(-5 * time.Minute)),
	}
	if rec := svc.buildSessionActivityRecorder(touchRow, touchDigest, now); rec != nil {
		t.Fatal("expected touch-only recorder to be shed while touch map is saturated")
	}

	renewRow := store.ResolvedUserCredential{
		ID:                uuid.NewV4(),
		UserID:            public.NewUserID(),
		UserStatus:        public.UserActive,
		ExpiresAt:         now.Add(17 * time.Hour),
		AbsoluteExpiresAt: now.Add(72 * time.Hour),
		LastUsedAt:        new(now.Add(-10 * time.Second)),
	}
	if rec := svc.buildSessionActivityRecorder(renewRow, renewDigest, now); rec == nil {
		t.Fatal("expected due sliding renewal recorder to bypass saturated touch throttle map")
	}
}

func TestShouldNegativeCacheUserCredentialGraceWindow(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	revoked := now.Add(-time.Second)

	cases := []struct {
		name string
		kind authctx.CredentialKind
		row  store.ResolvedUserCredential
		want bool
	}{
		{
			name: "revoked_session",
			kind: authctx.CredentialSession,
			row:  store.ResolvedUserCredential{RevokedAt: &revoked, ExpiresAt: now.Add(time.Hour), AbsoluteExpiresAt: now.Add(24 * time.Hour)},
			want: true,
		},
		{
			name: "suspended_live_session",
			kind: authctx.CredentialSession,
			row:  store.ResolvedUserCredential{ExpiresAt: now.Add(time.Hour), AbsoluteExpiresAt: now.Add(24 * time.Hour)},
			want: false,
		},
		{
			name: "idle_expired_within_grace",
			kind: authctx.CredentialSession,
			row:  store.ResolvedUserCredential{ExpiresAt: now.Add(-10 * time.Second), AbsoluteExpiresAt: now.Add(24 * time.Hour)},
			want: false,
		},
		{
			name: "idle_expired_at_grace_boundary",
			kind: authctx.CredentialSession,
			row:  store.ResolvedUserCredential{ExpiresAt: now.Add(-credentialNegativeTTL), AbsoluteExpiresAt: now.Add(24 * time.Hour)},
			want: true,
		},
		{
			name: "past_absolute_cap",
			kind: authctx.CredentialSession,
			row:  store.ResolvedUserCredential{ExpiresAt: now.Add(-time.Second), AbsoluteExpiresAt: now.Add(-time.Second)},
			want: true,
		},
		{
			name: "expired_pat",
			kind: authctx.CredentialPAT,
			row:  store.ResolvedUserCredential{ExpiresAt: now.Add(-time.Second)},
			want: true,
		},
	}

	for _, tc := range cases {
		if got := shouldNegativeCacheUserCredential(tc.kind, now, tc.row); got != tc.want {
			t.Errorf("%s: shouldNegativeCacheUserCredential = %v, want %v", tc.name, got, tc.want)
		}
	}
}
